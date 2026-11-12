package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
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

func TestIndexCountComparison(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is required for index comparison regression tests")
	}
	output, err := exec.Command(nodePath, "--test", "testdata/index_count.test.js").CombinedOutput()
	if err != nil {
		t.Fatalf("index comparison regression tests failed: %v\n%s", err, output)
	}
}

func TestClusterStabilitySummary(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is required for cluster stability regression tests")
	}
	output, err := exec.Command(nodePath, "--test", "testdata/cluster_stability.test.js").CombinedOutput()
	if err != nil {
		t.Fatalf("cluster stability regression tests failed: %v\n%s", err, output)
	}
}

func TestTaskProgressReportsEveryResult(t *testing.T) {
	for _, interactive := range []bool{false, true} {
		for _, taskStatus := range []string{"OK", "WARN", "ERROR", "SKIP"} {
			t.Run(fmt.Sprintf("interactive=%t/%s", interactive, taskStatus), func(t *testing.T) {
				var output bytes.Buffer
				want := TaskResult{Task: "example", Status: taskStatus, Message: "details remain in the report"}
				got := runTaskWithProgress(&output, interactive, 6, 7, "tasks/example.js", func() TaskResult { return want })
				if got.Task != want.Task || got.Status != want.Status || got.Message != want.Message {
					t.Fatalf("result changed: got %+v, want %+v", got, want)
				}
				text := output.String()
				if !strings.Contains(text, "[7/7] "+taskStatus) || !strings.Contains(text, "example (") || !strings.HasSuffix(text, "\n") {
					t.Fatalf("missing completion progress: %q", text)
				}
				if strings.Contains(text, want.Message) {
					t.Fatal("progress should not print task data or error details")
				}
				if !interactive && (!strings.Contains(text, "[7/7] RUNNING example") || strings.ContainsAny(text, "\r\x1b")) {
					t.Fatalf("redirected progress must be plain lines: %q", text)
				}
			})
		}
	}
}

type progressRefreshWriter struct {
	bytes.Buffer
	refreshed chan struct{}
}

func (writer *progressRefreshWriter) Write(data []byte) (int, error) {
	if strings.Contains(string(data), "/ index_count") {
		select {
		case writer.refreshed <- struct{}{}:
		default:
		}
	}
	return writer.Buffer.Write(data)
}

func (writer *progressRefreshWriter) WriteString(text string) (int, error) {
	return writer.Write([]byte(text))
}

func TestTaskProgressRefreshesWhileTaskIsRunning(t *testing.T) {
	writer := &progressRefreshWriter{refreshed: make(chan struct{}, 1)}
	release := make(chan struct{})
	finished := make(chan TaskResult, 1)
	go func() {
		finished <- runTaskWithProgress(writer, true, 4, 7, "tasks/index_count.js", func() TaskResult {
			<-release
			return TaskResult{Status: "OK"}
		})
	}()
	select {
	case <-writer.refreshed:
	case <-time.After(5 * time.Second):
		close(release)
		<-finished
		t.Fatalf("progress did not refresh while the task was blocked: %q", writer.String())
	}
	close(release)
	result := <-finished
	if result.Status != "OK" || !strings.Contains(writer.String(), "[5/7] OK") {
		t.Fatalf("missing final result: %q", writer.String())
	}
}

func TestCLIProgress(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper uses a POSIX shell")
	}
	tempDir := t.TempDir()
	binaryPath := filepath.Join(tempDir, "precutover")
	if output, err := exec.Command("go", "build", "-o", binaryPath, ".").CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, output)
	}
	helperPath := filepath.Join(tempDir, "fake-mongosh")
	helper := `#!/bin/sh
input=$(/bin/cat)
case "$input" in
  *"var INDEX_COMPARISON_MODE=\"$EXPECTED_INDEX_MODE\";"*) ;;
  *) printf '%s\n' 'Unexpected comparison mode' >&2; exit 1 ;;
esac
printf '%s\n' '{"task":"fake","status":"OK","message":"completed"}'
`
	if err := os.WriteFile(helperPath, []byte(helper), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(sourceURIEnv, "mongodb://source.example/admin")
	t.Setenv(destURIEnv, "mongodb://destination.example/admin")
	tasks, err := readEmbeddedTasks()
	if err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct{ noProgress, strict bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
		noProgress := testCase.noProgress
		t.Run(fmt.Sprintf("no-progress=%t/strict=%t", noProgress, testCase.strict), func(t *testing.T) {
			reportPath := filepath.Join(tempDir, fmt.Sprintf("report-%t-%t.json", noProgress, testCase.strict))
			args := []string{"--mongosh-path", helperPath, "--out", reportPath}
			expectedMode := "mongosync-precommit"
			if testCase.strict {
				args = append(args, "--strict")
				expectedMode = "strict"
			}
			if noProgress {
				args = append(args, "--no-progress")
			}
			command := exec.Command(binaryPath, args...)
			command.Dir = tempDir
			command.Env = append(os.Environ(), "EXPECTED_INDEX_MODE="+expectedMode)
			var stderr bytes.Buffer
			command.Stderr = &stderr
			stdout, err := command.Output()
			if err != nil {
				t.Fatalf("run CLI: %v\n%s", err, stderr.String())
			}
			if strings.Contains(string(stdout), "RUNNING") || strings.Contains(string(stdout), "[1/") {
				t.Fatalf("progress leaked to stdout: %s", stdout)
			}
			if noProgress {
				if stderr.Len() != 0 {
					t.Fatalf("--no-progress wrote to stderr: %q", stderr.String())
				}
			} else {
				if !strings.Contains(stderr.String(), fmt.Sprintf("[1/%d] RUNNING", len(tasks))) ||
					!strings.Contains(stderr.String(), fmt.Sprintf("[%d/%d] OK", len(tasks), len(tasks))) {
					t.Fatalf("missing CLI progress: %q", stderr.String())
				}
				if strings.ContainsAny(stderr.String(), "\r\x1b") {
					t.Fatalf("redirected progress contains terminal controls: %q", stderr.String())
				}
			}
			data, err := os.ReadFile(reportPath)
			if err != nil {
				t.Fatal(err)
			}
			var report JSONReport
			if err := json.Unmarshal(data, &report); err != nil {
				t.Fatal(err)
			}
			if len(report.Results) != len(tasks) {
				t.Fatalf("report has %d results, want %d", len(report.Results), len(tasks))
			}
			for _, result := range report.Results {
				if result.Status != "OK" {
					t.Fatalf("task did not receive mode %q: %+v", expectedMode, result)
				}
			}
		})
	}
	help, err := exec.Command(binaryPath, "--help").CombinedOutput()
	if err != nil || !strings.Contains(string(help), "-strict") || strings.Contains(string(help), "-index-mode") {
		t.Fatalf("unexpected CLI help: %v\n%s", err, help)
	}
	for _, args := range [][]string{{"--strict=invalid"}, {"--index-mode", "strict"}} {
		output, err := exec.Command(binaryPath, args...).CombinedOutput()
		if exitError, ok := err.(*exec.ExitError); !ok || exitError.ExitCode() != 2 {
			t.Fatalf("invalid flags %v were not rejected: %v\n%s", args, err, output)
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
	if !strings.Contains(taskText, `var INDEX_COMPARISON_MODE="mongosync-precommit";`) {
		t.Fatal("default index comparison mode was not delivered through stdin")
	}

	result = runScriptBody(logger, helperPath, taskPath, sourceURI, destURI, 0.25, 5*time.Second, []byte(`print(JSON.stringify({task: "unused"}));`), "strict")
	if result.Status != "OK" {
		t.Fatalf("runScriptBody returned %s: %s", result.Status, result.Message)
	}
	taskInput, err = os.ReadFile(taskCapturePath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(taskInput), `var INDEX_COMPARISON_MODE="strict";`) {
		t.Fatal("strict index comparison mode was not delivered through stdin")
	}

	t.Setenv("FAKE_MONGOSH_FAIL", "1")
	failed := runScript(logger, helperPath, taskPath, sourceURI, destURI, 0.25, 5*time.Second)
	if failed.Status != "ERROR" || !strings.Contains(failed.Message, "mongosh process failed") {
		t.Fatalf("non-zero mongosh exit was not reported as ERROR: %s: %s", failed.Status, failed.Message)
	}
}
