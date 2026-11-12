package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestReadURIFileRequiresOwnerOnlyPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits are not supported on Windows")
	}
	path := filepath.Join(t.TempDir(), "mongodb-uri")
	if err := os.WriteFile(path, []byte("mongodb://user:pass@example/admin\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := readURIFile(path)
	if err != nil {
		t.Fatalf("read secure URI file: %v", err)
	}
	if got != "mongodb://user:pass@example/admin" {
		t.Fatalf("unexpected URI: %q", got)
	}

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readURIFile(path); err == nil || !strings.Contains(err.Error(), "owner-only") {
		t.Fatalf("expected insecure-permissions error, got %v", err)
	}
}

func TestEmbeddedTasksAreAvailable(t *testing.T) {
	sourcePaths, err := filepath.Glob("tasks/*.js")
	if err != nil {
		t.Fatal(err)
	}
	if len(sourcePaths) == 0 {
		t.Fatal("no task scripts found in tasks/")
	}
	tasks, err := readEmbeddedTasks()
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != len(sourcePaths) {
		t.Fatalf("embedded task count = %d, want %d", len(tasks), len(sourcePaths))
	}
	for taskIndex, task := range tasks {
		expectedPath := filepath.ToSlash(sourcePaths[taskIndex])
		if task.path != expectedPath {
			t.Errorf("embedded task path = %q, want %q", task.path, expectedPath)
		}
		sourceBody, err := os.ReadFile(sourcePaths[taskIndex])
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(task.body, sourceBody) {
			t.Errorf("embedded task %s does not match source %s", task.path, expectedPath)
		}
		if len(task.body) == 0 {
			t.Errorf("embedded task %s has empty source", task.path)
		}
		if !strings.HasPrefix(task.path, "tasks/") || !strings.HasSuffix(task.path, ".js") {
			t.Errorf("unexpected embedded task path: %s", task.path)
		}
	}
}

func TestResolveMongoshPathAcceptsExplicitExecutable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses a POSIX executable")
	}
	path := filepath.Join(t.TempDir(), "mongosh-test")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := resolveMongoshPath(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != path {
		t.Fatalf("resolved path = %q, want %q", got, path)
	}
}

func TestResolveMongoshPathRejectsExplicitEmptyValue(t *testing.T) {
	for _, value := range []string{"", "   "} {
		if _, err := resolveMongoshPath(value); err == nil {
			t.Fatalf("expected executable value %q to fail", value)
		}
	}
}

func TestResolveURIRejectsMultipleSources(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mongodb-uri")
	if err := os.WriteFile(path, []byte("mongodb://file-value/admin"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(sourceURIEnv, "mongodb://environment-value/admin")

	if _, _, err := resolveURI(path, sourceURIEnv); err == nil {
		t.Fatal("expected conflicting URI sources to be rejected")
	}
}

func TestOutputFilesAreOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits are not supported on Windows")
	}
	testDir := t.TempDir()
	paths := []string{
		filepath.Join(testDir, "report.json"),
		filepath.Join(testDir, "summary.csv"),
		filepath.Join(testDir, "index_details.csv"),
	}
	for _, path := range paths {
		if err := os.WriteFile(path, []byte("old output"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeJSON(paths[0], map[string]string{"status": "OK"}); err != nil {
		t.Fatal(err)
	}
	if err := writeSummaryCSV(paths[1], []TaskResult{{Task: "test", Status: "OK", Message: "done"}}); err != nil {
		t.Fatal(err)
	}
	if err := writeIndexDetailsFromQuickSummary(paths[2], []any{}); err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != privateFileMode {
			t.Errorf("%s permissions = %04o, want %04o", path, got, privateFileMode)
		}
	}
}

func TestSanitizeURIRedactsSensitiveQueryParameters(t *testing.T) {
	input := "mongodb://user:primary-pass@example/admin?tlsCertificateKeyFilePassword=tls-pass&proxyPassword=proxy-pass&authMechanismProperties=SERVICE_NAME%3Amongodb%2CAWS_SESSION_TOKEN%3Daws-pass&applicationName=precutover"
	got := sanitizeURI(input)
	for _, secret := range []string{"primary-pass", "tls-pass", "proxy-pass", "aws-pass"} {
		if strings.Contains(got, secret) {
			t.Fatalf("secret %q survived sanitization: %s", secret, got)
		}
	}
	for _, marker := range []string{"***:***@", "tlsCertificateKeyFilePassword=%2A%2A%2A", "proxyPassword=%2A%2A%2A", "AWS_SESSION_TOKEN%3D%2A%2A%2A", "applicationName=precutover"} {
		if !strings.Contains(got, marker) {
			t.Fatalf("expected marker %q in sanitized URI: %s", marker, got)
		}
	}
}

func TestSanitizeURIFallbackRedactsUserInfoWhenQueryMalformed(t *testing.T) {
	input := "******example/admin?proxyPassword=%zz"
	got := sanitizeURI(input)
	if strings.Contains(got, "primary-pass") {
		t.Fatalf("primary password survived fallback sanitization: %s", got)
	}
	if got != "******example/admin?REDACTED_QUERY" {
		t.Fatalf("unexpected fallback sanitization result: %s", got)
	}
}

func TestRunScriptKeepsCredentialsOutOfChildMetadata(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper uses a POSIX shell")
	}

	tempDir := t.TempDir()
	argsPath := filepath.Join(tempDir, "args")
	taskCapturePath := filepath.Join(tempDir, "task-input")
	helperPath := filepath.Join(tempDir, "fake-mongosh")
	taskPath := filepath.Join(tempDir, "task.js")
	logPath := filepath.Join(tempDir, "test.log")

	helper := `#!/bin/sh
printf '%s\n' "$@" > "$CAPTURE_ARGS"
if [ "${PRECUTOVER_SOURCE_URI+x}" = x ] || [ "${PRECUTOVER_DEST_URI+x}" = x ]; then
  printf '%s\n' '{"task":"fake_task","status":"ERROR","message":"URI environment leaked to child"}'
  exit 0
fi
if [ "${FAKE_MONGOSH_FAIL+x}" = x ]; then
  printf '%s\n' '{"task":"fake_task","status":"OK","message":"misleading output"}'
  exit 7
fi
/bin/cat > "$CAPTURE_TASK"
printf '%s\n' '{"task":"fake_task","status":"OK","message":"completed"}'
`
	if err := os.WriteFile(helperPath, []byte(helper), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(taskPath, []byte(`print(JSON.stringify({task: "unused"}));`), 0o600); err != nil {
		t.Fatal(err)
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	logger := &TextLogger{f: logFile, Path: logPath}
	defer logger.Close()

	const sourceURI = "mongodb://source-user:source-secret@source.example/admin"
	const destURI = "mongodb://dest-user:dest-secret@dest.example/admin"
	t.Setenv(sourceURIEnv, sourceURI)
	t.Setenv(destURIEnv, destURI)
	t.Setenv("CAPTURE_ARGS", argsPath)
	t.Setenv("CAPTURE_TASK", taskCapturePath)

	result := runScript(logger, helperPath, taskPath, sourceURI, destURI, 0.25, 5*time.Second)
	if result.Status != "OK" {
		t.Fatalf("runScript returned %s: %s", result.Status, result.Message)
	}

	args, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(args), sourceURI) || strings.Contains(string(args), destURI) {
		t.Fatal("URI leaked into child arguments")
	}
	argLines := strings.Fields(string(args))
	if len(argLines) != 3 || argLines[0] != "--nodb" || argLines[1] != "--quiet" || argLines[2] != "--norc" {
		t.Fatalf("unexpected child arguments:\n%s", args)
	}

	taskInput, err := os.ReadFile(taskCapturePath)
	if err != nil {
		t.Fatal(err)
	}
	taskText := string(taskInput)
	if !strings.Contains(taskText, `var SOURCE_URI="mongodb://source-user:source-secret@source.example/admin";`) {
		t.Fatal("source URI was not delivered through stdin")
	}
	if !strings.Contains(taskText, `var DEST_URI="mongodb://dest-user:dest-secret@dest.example/admin";`) {
		t.Fatal("destination URI was not delivered through stdin")
	}
	if !strings.Contains(taskText, `print(JSON.stringify({task: "unused"}));`) {
		t.Fatal("task body was not delivered through stdin")
	}

	t.Setenv("FAKE_MONGOSH_FAIL", "1")
	failed := runScript(logger, helperPath, taskPath, sourceURI, destURI, 0.25, 5*time.Second)
	if failed.Status != "ERROR" || !strings.Contains(failed.Message, "mongosh process failed") {
		t.Fatalf("non-zero mongosh exit was not reported as ERROR: %s: %s", failed.Status, failed.Message)
	}
}
