package sandbox

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSandboxBuildersMaskCredentialsAndProtectVault(t *testing.T) {
	workDir := t.TempDir()
	vaultDir := filepath.Join(workDir, "local")
	if err := os.Mkdir(vaultDir, 0o700); err != nil {
		t.Fatal(err)
	}
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)

	memoryDir := filepath.Join(vaultDir, "memory")
	privateDir := filepath.Join(vaultDir, "private")
	notesDir := filepath.Join(vaultDir, "notes")
	inboxDir := filepath.Join(vaultDir, "inbox")
	for _, dir := range []string{memoryDir, privateDir, notesDir, inboxDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	sshDir := filepath.Join(homeDir, ".ssh")
	gnupgDir := filepath.Join(homeDir, ".gnupg")
	awsDir := filepath.Join(homeDir, ".aws")
	gcloudDir := filepath.Join(homeDir, ".config", "gcloud")
	ghDir := filepath.Join(homeDir, ".config", "gh")
	xurlFile := filepath.Join(homeDir, ".xurl")
	pluginsDir := filepath.Join(homeDir, ".gemini", "config", "plugins")
	for _, dir := range []string{sshDir, gnupgDir, awsDir, gcloudDir, ghDir, pluginsDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(xurlFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	wantArgs := []string{
		"--die-with-parent", "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp",
		"--unshare-net",
		"--bind", workDir, workDir,
		"--ro-bind", vaultDir, vaultDir,
		"--bind", notesDir, notesDir,
		"--bind", inboxDir, inboxDir,
		"--tmpfs", privateDir,
		"--ro-bind", "/dev/null", xurlFile,
		"--tmpfs", sshDir,
		"--tmpfs", gnupgDir,
		"--tmpfs", awsDir,
		"--tmpfs", gcloudDir,
		"--tmpfs", ghDir,
		"--tmpfs", pluginsDir,
		"--chdir", workDir,
		"--", "sh", "-c", "true",
	}
	if got := BuildBwrapArgs(vaultDir, workDir, true, []string{"sh", "-c", "true"}); !reflect.DeepEqual(got, wantArgs) {
		t.Fatalf("BuildBwrapArgs() = %#v, want %#v", got, wantArgs)
	}

	wantProfile := "(version 1)\n(allow default)\n(deny network*)\n"
	wantProfile += fmt.Sprintf("(deny file-write* (subpath %q))\n", vaultDir)
	wantProfile += fmt.Sprintf("(allow file-write* (subpath %q))\n", notesDir)
	wantProfile += fmt.Sprintf("(allow file-write* (subpath %q))\n", inboxDir)
	wantProfile += "(deny file-read* file-write* (subpath \"" + privateDir + "\"))\n"
	wantProfile += "(deny file-read* file-write* (literal \"" + xurlFile + "\"))\n"
	for _, path := range []string{sshDir, gnupgDir, awsDir, gcloudDir, ghDir, pluginsDir} {
		wantProfile += "(deny file-read* file-write* (subpath \"" + path + "\"))\n"
	}
	if got := BuildSeatbeltProfile(vaultDir, workDir, true); got != wantProfile {
		t.Fatalf("BuildSeatbeltProfile() =\n%s\nwant:\n%s", got, wantProfile)
	}
}

func TestBwrapProtectsVaultRootAndAllowsNotesAndInbox(t *testing.T) {
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("bwrap unavailable")
	}
	capability := DetectCapability()
	if !capability.Available || capability.Backend != "bwrap" {
		t.Skip("usable bwrap unavailable")
	}
	bwrap = capability.Binary
	homeDir := t.TempDir()
	xurlFile := filepath.Join(homeDir, ".xurl")
	if err := os.WriteFile(xurlFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	vaultDir := filepath.Join(workDir, "local")
	notesDir := filepath.Join(vaultDir, "notes")
	inboxDir := filepath.Join(vaultDir, "inbox")
	for _, dir := range []string{notesDir, inboxDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string]string{"MEMORY.md": "trusted-memory", "config.yaml": "sandbox: protected"} {
		if err := os.WriteFile(filepath.Join(vaultDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", homeDir)

	command := `test "$(cat "$1/MEMORY.md")" = trusted-memory || exit 1
 test "$(cat "$1/config.yaml")" = "sandbox: protected" || exit 1
 printf note > "$1/notes/from-sandbox.md" || exit 1
 printf inbox > "$1/inbox/from-sandbox.txt" || exit 1
 if printf changed > "$1/MEMORY.md" 2>/dev/null; then exit 1; fi
 if printf changed > "$1/config.yaml" 2>/dev/null; then exit 1; fi
 echo VAULT_BOUNDARY_ENFORCED`
	args := BuildBwrapArgs(vaultDir, workDir, false, []string{"sh", "-c", command, "sh", vaultDir})
	out, err := exec.Command(bwrap, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("bwrap: %v (%s)", err, out)
	}
	if !strings.Contains(string(out), "VAULT_BOUNDARY_ENFORCED") {
		t.Fatalf("bwrap did not protect Vault root or allow notes/inbox writes: %s", out)
	}
}

func TestTaskWorktreeStaysWritable(t *testing.T) {
	vaultDir := t.TempDir()
	worktree := filepath.Join(vaultDir, "worktrees", "repo-task")
	memoryDir := filepath.Join(vaultDir, "memory")
	for _, dir := range []string{worktree, memoryDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for workDir, writable := range map[string]bool{
		worktree:                             true,
		filepath.Join(vaultDir, "worktrees"): false,
		memoryDir:                            false,
		vaultDir:                             false,
	} {
		args := strings.Join(BuildBwrapArgs(vaultDir, workDir, false, []string{"true"}), " ")
		vaultAt := strings.LastIndex(args, "--ro-bind "+vaultDir+" "+vaultDir)
		workAt := strings.LastIndex(args, "--bind "+workDir+" "+workDir+" ")
		if vaultAt < 0 || workAt < 0 || (workAt > vaultAt) != writable {
			t.Errorf("BuildBwrapArgs() with workDir %q: writable = %v, want %v: %s", workDir, workAt > vaultAt, writable, args)
		}
		rule := fmt.Sprintf("(allow file-write* (subpath %q))", workDir)
		if got := strings.Contains(BuildSeatbeltProfile(vaultDir, workDir, false), rule); got != writable {
			t.Errorf("BuildSeatbeltProfile() with workDir %q: writable = %v, want %v", workDir, got, writable)
		}
	}

	if capability := DetectCapability(); !capability.Available || capability.Backend != "bwrap" {
		t.Skip("bwrap unavailable")
	}
	command := `echo x > file && ! echo x > "$1/config.yaml"`
	args := BuildBwrapArgs(vaultDir, worktree, false, []string{"sh", "-c", command, "sh", vaultDir})
	if out, err := exec.Command("bwrap", args...).CombinedOutput(); err != nil {
		t.Fatalf("bwrap: %v (%s)", err, out)
	}
}

func TestSeatbeltProtectsVaultAndCanonicalSymlinkTarget(t *testing.T) {
	vaultDir := t.TempDir()
	notesDir := filepath.Join(vaultDir, "notes")
	inboxDir := filepath.Join(vaultDir, "inbox")
	for _, dir := range []string{notesDir, inboxDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(t.TempDir(), "vault")
	if err := os.Symlink(vaultDir, link); err != nil {
		t.Fatal(err)
	}
	profile := BuildSeatbeltProfile(link, "", false)
	for _, rule := range []string{
		fmt.Sprintf("(deny file-write* (subpath %q))", link),
		fmt.Sprintf("(deny file-write* (subpath %q))", vaultDir),
		fmt.Sprintf("(allow file-write* (subpath %q))", filepath.Join(link, "notes")),
		fmt.Sprintf("(allow file-write* (subpath %q))", filepath.Join(link, "inbox")),
		fmt.Sprintf("(allow file-write* (subpath %q))", notesDir),
		fmt.Sprintf("(allow file-write* (subpath %q))", inboxDir),
	} {
		if !strings.Contains(profile, rule) {
			t.Errorf("BuildSeatbeltProfile() missing %q:\n%s", rule, profile)
		}
	}
}

func TestSeatbeltEscapesCredentialPathsOnce(t *testing.T) {
	homeDir := filepath.Join(t.TempDir(), `quoted"slash\home`)
	pluginsDir := filepath.Join(homeDir, ".gemini", "config", "plugins")
	if err := os.MkdirAll(pluginsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", homeDir)
	want := fmt.Sprintf("(deny file-read* file-write* (subpath %q))", pluginsDir)
	if got := BuildSeatbeltProfile("", "", false); !strings.Contains(got, want) {
		t.Fatalf("BuildSeatbeltProfile() missing single-escaped credential rule %q:\n%s", want, got)
	}
}

func TestSandboxBuildersMaskXurlDirectory(t *testing.T) {
	homeDir := t.TempDir()
	xurlDir := filepath.Join(homeDir, ".xurl")
	if err := os.MkdirAll(xurlDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", homeDir)

	args := BuildBwrapArgs("", "", false, []string{"true"})
	foundTmpfs := false
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--tmpfs" && args[i+1] == xurlDir {
			foundTmpfs = true
			break
		}
	}
	if !foundTmpfs {
		t.Fatalf("BuildBwrapArgs() did not mask directory %q with tmpfs: %#v", xurlDir, args)
	}
	if got := BuildSeatbeltProfile("", "", false); !strings.Contains(got, `(deny file-read* file-write* (subpath "`+xurlDir+`"))`) {
		t.Fatalf("BuildSeatbeltProfile() = %q, want deny rule for %q", got, xurlDir)
	}
}

func TestSanitizedEnvAndSandboxProfileGeneration(t *testing.T) {
	vaultDir := t.TempDir()
	privDir := filepath.Join(vaultDir, "private", "gmail")
	if err := os.MkdirAll(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(privDir, "tokens.json")
	if err := os.WriteFile(secretFile, []byte(`{"access_token":"secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ANTIGRAVITY_CSRF_TOKEN", "do-not-leak-csrf")
	t.Setenv("OPENAI_API_KEY", "sk-do-not-leak")
	t.Setenv("HQ_VAULT_DIR", "/stale/parent/vault")
	env := SanitizedEnv(vaultDir)
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "ANTIGRAVITY_CSRF_TOKEN=") || strings.Contains(joined, "OPENAI_API_KEY=") {
		t.Fatalf("SanitizedEnv leaked sensitive env vars:\n%s", joined)
	}
	if !strings.Contains(joined, "HQ_VAULT_DIR="+vaultDir) {
		t.Fatalf("expected HQ_VAULT_DIR in SanitizedEnv, got:\n%s", joined)
	}

	bwrapArgs := BuildBwrapArgs(vaultDir, vaultDir, true, []string{"sh", "-c", "ls"})
	bwrapJoined := strings.Join(bwrapArgs, " ")
	if !strings.Contains(bwrapJoined, "--unshare-net") || !strings.Contains(bwrapJoined, "--tmpfs "+filepath.Join(vaultDir, "private")) {
		t.Fatalf("expected --unshare-net and --tmpfs private mask in bwrap args, got:\n%s", bwrapJoined)
	}

	sbpl := BuildSeatbeltProfile(vaultDir, "", true)
	if !strings.Contains(sbpl, "(deny network*)") || !strings.Contains(sbpl, filepath.Join(vaultDir, "private")) {
		t.Fatalf("expected network deny and private subpath deny in Seatbelt profile, got:\n%s", sbpl)
	}

	// If OS sandbox is active on this runner, verify child command truly cannot read tokens.json!
	cmd, sandboxed, err := BuildCommand(context.Background(), vaultDir, vaultDir, false, []string{"sh", "-c", "cat " + secretFile + " >/dev/null 2>&1 && echo LEAKED || echo MASKED"})
	if err != nil {
		t.Fatalf("BuildCommand: %v", err)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sandboxed command execution failed (sandboxed=%v): %v (%s)", sandboxed, err, string(out))
	}
	if sandboxed && !strings.Contains(string(out), "MASKED") {
		t.Fatalf("expected private/gmail/tokens.json to be masked inside OS sandbox, got: %s", string(out))
	}

	// Verify Seatbelt profile includes canonical resolved path when vaultDir traverses a symlink (e.g. macOS /var -> /private/var)
	symBase := t.TempDir()
	realPrivateVar := filepath.Join(symBase, "private", "var", "vault")
	aliasVar := filepath.Join(symBase, "var")
	if err := os.MkdirAll(filepath.Join(realPrivateVar, "private"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(symBase, "private", "var"), aliasVar); err != nil {
		t.Fatal(err)
	}
	symProfile := BuildSeatbeltProfile(filepath.Join(aliasVar, "vault"), "", false)
	if !strings.Contains(symProfile, filepath.Join(realPrivateVar, "private")) {
		t.Fatalf("expected Seatbelt profile to include canonical resolved subpath %s, got:\n%s", filepath.Join(realPrivateVar, "private"), symProfile)
	}
}
