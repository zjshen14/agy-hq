package rsi

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func seedEvalConversation(t *testing.T, vaultDir, brainDir, dateDir, ts, convID string, grossTokens int64, turns int) {
	t.Helper()
	if grossTokens > 0 {
		trDir := filepath.Join(brainDir, convID, ".system_generated", "logs")
		if err := os.MkdirAll(trDir, 0o700); err != nil {
			t.Fatalf("mkdir transcript dir: %v", err)
		}
		line := fmt.Sprintf(
			`{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","created_at":%q,"content":"run task"}`+"\n"+
				`{"step_index":1,"type":"PLANNER_RESPONSE","source":"MODEL","created_at":%q,"input_tokens":%d,"output_tokens":0,"content":"done"}`+"\n",
			ts, ts, grossTokens,
		)
		if err := os.WriteFile(filepath.Join(trDir, "transcript.jsonl"), []byte(line), 0o600); err != nil {
			t.Fatalf("write transcript: %v", err)
		}
	}
	jDir := filepath.Join(vaultDir, "memory", "journal", dateDir)
	if err := os.MkdirAll(jDir, 0o755); err != nil {
		t.Fatalf("mkdir journal dir: %v", err)
	}
	for i := 1; i <= turns; i++ {
		rec, _ := json.Marshal(map[string]any{
			"timestamp":      ts,
			"conversationId": convID,
			"executionNum":   i,
			"userPrompt":     "check status",
		})
		name := fmt.Sprintf("%s-%d.json", convID, i)
		if err := os.WriteFile(filepath.Join(jDir, name), rec, 0o644); err != nil {
			t.Fatalf("write journal: %v", err)
		}
	}
}

func TestEvaluateRunawaySessionTailSpend(t *testing.T) {
	vaultDir := t.TempDir()
	brainDir := filepath.Join(t.TempDir(), "brain")
	t.Setenv("HQ_BRAIN_DIR", brainDir)

	now := time.Now().UTC()
	dateDir := now.Format("2006-01-02")
	ts := now.Format(time.RFC3339)

	var heldIDs, selIDs []string
	for i := 0; len(heldIDs) < 20 || len(selIDs) < 10; i++ {
		cid := fmt.Sprintf("conv-eval-%03d", i)
		if IsHeldOutConversation(cid) {
			if len(heldIDs) < 20 {
				heldIDs = append(heldIDs, cid)
			}
		} else if len(selIDs) < 10 {
			selIDs = append(selIDs, cid)
		}
	}

	// HeldOut: 19 short sessions (5 turns each, 1k tokens) + 1 runaway session (1 turn, 500k tokens).
	runawayID := heldIDs[19]
	for _, cid := range heldIDs[:19] {
		seedEvalConversation(t, vaultDir, brainDir, dateDir, ts, cid, 1000, 5)
	}
	seedEvalConversation(t, vaultDir, brainDir, dateDir, ts, runawayID, 500000, 1)

	// Selection: 10 short sessions (2 turns each, 2k tokens).
	for _, cid := range selIDs {
		seedEvalConversation(t, vaultDir, brainDir, dateDir, ts, cid, 2000, 2)
	}

	rep, err := Evaluate(vaultDir, 14*24*time.Hour)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}

	if rep.HeldOut.Conversations != 20 || rep.HeldOut.Turns != 96 {
		t.Fatalf("unexpected HeldOut counts: convs=%d turns=%d", rep.HeldOut.Conversations, rep.HeldOut.Turns)
	}
	if rep.HeldOut.MeanTokensPerTurn >= 10000 {
		t.Fatalf("expected MeanTokensPerTurn to be diluted by short turns (<10000), got %.2f", rep.HeldOut.MeanTokensPerTurn)
	}
	if rep.HeldOut.MaxTokensPerSession != 500000 {
		t.Fatalf("expected HeldOut MaxTokensPerSession=500000, got %d", rep.HeldOut.MaxTokensPerSession)
	}
	if rep.HeldOut.MaxTokensSessionID != runawayID {
		t.Fatalf("expected HeldOut MaxTokensSessionID=%q, got %q", runawayID, rep.HeldOut.MaxTokensSessionID)
	}
	if rep.HeldOut.P95TokensPerSession != 1000 {
		t.Fatalf("expected HeldOut P95TokensPerSession=1000 (19th of 20), got %d", rep.HeldOut.P95TokensPerSession)
	}
	if rep.HeldOut.P99TokensPerSession != 500000 {
		t.Fatalf("expected HeldOut P99TokensPerSession=500000 (20th of 20), got %d", rep.HeldOut.P99TokensPerSession)
	}

	if rep.Selection.Conversations != 10 || rep.Selection.Turns != 20 {
		t.Fatalf("unexpected Selection counts: convs=%d turns=%d", rep.Selection.Conversations, rep.Selection.Turns)
	}
	if rep.Selection.MaxTokensPerSession != 2000 || rep.Selection.P95TokensPerSession != 2000 || rep.Selection.P99TokensPerSession != 2000 {
		t.Fatalf("expected Selection tail spend all 2000, got %+v", rep.Selection)
	}
	if rep.Selection.MaxTokensSessionID != selIDs[0] {
		t.Fatalf("expected deterministic tie-break Selection MaxTokensSessionID=%q, got %q", selIDs[0], rep.Selection.MaxTokensSessionID)
	}

	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal EvalReport: %v", err)
	}
	var decoded struct {
		HeldOut map[string]any `json:"heldOut"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal EvalReport: %v", err)
	}
	for _, key := range []string{"maxTokensPerSession", "p95TokensPerSession", "p99TokensPerSession", "maxTokensSessionId"} {
		if _, ok := decoded.HeldOut[key]; !ok {
			t.Fatalf("expected JSON key %q in heldOut, got %v", key, decoded.HeldOut)
		}
	}
}

func TestPopulateSessionTokenTailEdgeCases(t *testing.T) {
	var empty EvalSplitMetrics
	populateSessionTokenTail(&empty, map[string]int64{"conv-zero": 0})
	if empty.MaxTokensPerSession != 0 || empty.P95TokensPerSession != 0 || empty.P99TokensPerSession != 0 || empty.MaxTokensSessionID != "" {
		t.Fatalf("expected all zeros for zero-token sessions, got %+v", empty)
	}

	convTokens := make(map[string]int64, 100)
	for i := 1; i <= 100; i++ {
		convTokens[fmt.Sprintf("conv-%03d", i)] = int64(i * 100)
	}
	var m EvalSplitMetrics
	populateSessionTokenTail(&m, convTokens)
	if m.MaxTokensPerSession != 10000 || m.MaxTokensSessionID != "conv-100" {
		t.Fatalf("expected max=10000 conv-100, got max=%d id=%q", m.MaxTokensPerSession, m.MaxTokensSessionID)
	}
	if m.P95TokensPerSession != 9500 || m.P99TokensPerSession != 9900 {
		t.Fatalf("expected p95=9500 p99=9900, got p95=%d p99=%d", m.P95TokensPerSession, m.P99TokensPerSession)
	}
}

func TestEvaluateSessionTailUsesConversationGrossTokens(t *testing.T) {
	vaultDir := t.TempDir()
	brainDir := filepath.Join(t.TempDir(), "brain")
	t.Setenv("HQ_BRAIN_DIR", brainDir)

	now := time.Now().UTC()
	dateDir := now.Format("2006-01-02")
	ts := now.Format(time.RFC3339)

	var convID string
	for i := 0; convID == ""; i++ {
		cid := fmt.Sprintf("conv-gross-%03d", i)
		if IsHeldOutConversation(cid) {
			convID = cid
		}
	}

	seedEvalConversation(t, vaultDir, brainDir, dateDir, ts, convID, 500000, 1)
	rec, _ := json.Marshal(map[string]any{
		"timestamp":          ts,
		"conversationId":     convID,
		"executionNum":       1,
		"userPrompt":         "check status",
		"turnUncachedTokens": 1200,
	})
	jPath := filepath.Join(vaultDir, "memory", "journal", dateDir, fmt.Sprintf("%s-1.json", convID))
	if err := os.WriteFile(jPath, rec, 0o644); err != nil {
		t.Fatalf("write journal: %v", err)
	}

	rep, err := Evaluate(vaultDir, 14*24*time.Hour)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if rep.HeldOut.MaxTokensPerSession != 500000 || rep.HeldOut.MaxTokensSessionID != convID {
		t.Fatalf("expected gross max=500000 id=%q, got max=%d id=%q", convID, rep.HeldOut.MaxTokensPerSession, rep.HeldOut.MaxTokensSessionID)
	}
	if rep.HeldOut.P95TokensPerSession != 500000 || rep.HeldOut.P99TokensPerSession != 500000 {
		t.Fatalf("expected gross p95/p99=500000, got p95=%d p99=%d", rep.HeldOut.P95TokensPerSession, rep.HeldOut.P99TokensPerSession)
	}
	if rep.HeldOut.MeanTokensPerTurn != 1200 || rep.HeldOut.MedianUncachedTokens != 1200 {
		t.Fatalf("expected uncached mean/median=1200, got mean=%.2f median=%.2f", rep.HeldOut.MeanTokensPerTurn, rep.HeldOut.MedianUncachedTokens)
	}
}
