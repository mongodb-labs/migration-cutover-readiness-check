package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestApplicationIdentity(t *testing.T) {
	if appName != "migration-cutover-readiness-check" {
		t.Fatalf("unexpected application name: %s", appName)
	}
	if sourceURIEnv != "MIGRATION_CUTOVER_READINESS_CHECK_SOURCE_URI" || destURIEnv != "MIGRATION_CUTOVER_READINESS_CHECK_DEST_URI" {
		t.Fatal("URI environment variables do not match the application name")
	}
	output, err := json.Marshal(JSONReport{MigrationCutoverReadinessCheckVersion: appVersion, Results: []TaskResult{}})
	if err != nil {
		t.Fatal(err)
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(output, &envelope); err != nil {
		t.Fatal(err)
	}
	version, _ := json.Marshal(appVersion)
	if len(envelope) != 2 || !bytes.Equal(envelope["migrationCutoverReadinessCheckVersion"], version) || string(envelope["results"]) != "[]" {
		t.Fatalf("unexpected report schema: %s", output)
	}
}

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

func TestThirdPartyNotices(t *testing.T) {
	noticeBytes, err := os.ReadFile("THIRD_PARTY_NOTICES.md")
	if err != nil {
		t.Fatal(err)
	}
	normalize := func(text string) string {
		return strings.Join(strings.Fields(strings.ReplaceAll(text, "\u00a9", "(c)")), " ")
	}
	notices := normalize(string(noticeBytes))
	words := make(map[string]bool)
	for _, word := range strings.Fields(notices) {
		words[strings.Trim(word, ",:;()`")] = true
	}
	if !words[runtime.Version()] {
		t.Fatalf("review third-party notices for compiler %s", runtime.Version())
	}
	checkFile := func(filePath string) {
		t.Helper()
		text, err := os.ReadFile(filePath)
		if err != nil {
			t.Fatal(err)
		}
		if len(bytes.TrimSpace(text)) == 0 || !strings.Contains(notices, normalize(string(text))) {
			t.Errorf("third-party notices do not retain %s", filePath)
		}
	}
	checkFile(filepath.Join(runtime.GOROOT(), "LICENSE"))
	for _, moduleName := range []string{"crypto", "net", "sys", "text"} {
		for _, fileName := range []string{"LICENSE", "PATENTS"} {
			checkFile(filepath.Join(runtime.GOROOT(), "src", "vendor", "golang.org", "x", moduleName, fileName))
		}
	}
	checkedModules := make(map[string]bool)
	for _, goos := range []string{"darwin", "linux"} {
		for _, goarch := range []string{"amd64", "arm64"} {
			command := exec.Command("go", "list", "-mod=readonly", "-deps", "-json", ".")
			command.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+goarch)
			output, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("list %s/%s dependencies: %v\n%s", goos, goarch, err, output)
			}
			decoder := json.NewDecoder(bytes.NewReader(output))
			for {
				var dependency struct {
					Module *struct {
						Path, Version, Dir string
						Main               bool
						Replace            *json.RawMessage
					}
				}
				if err := decoder.Decode(&dependency); err == io.EOF {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				module := dependency.Module
				if module == nil || module.Main || checkedModules[module.Path] {
					continue
				}
				checkedModules[module.Path] = true
				if module.Replace != nil || !words[module.Path] || !words[module.Version] {
					t.Errorf("review third-party notices for %s@%s (replacement: %t)", module.Path, module.Version, module.Replace != nil)
				}
				files, err := os.ReadDir(module.Dir)
				if err != nil {
					t.Fatal(err)
				}
				foundLicense := false
				for _, file := range files {
					name := strings.ToUpper(file.Name())
					isLicense := strings.HasPrefix(name, "LICENSE") || strings.HasPrefix(name, "LICENCE") || strings.HasPrefix(name, "COPYING")
					if !file.IsDir() && (isLicense || strings.HasPrefix(name, "NOTICE") || strings.HasPrefix(name, "PATENTS")) {
						checkFile(filepath.Join(module.Dir, file.Name()))
						foundLicense = foundLicense || isLicense
					}
				}
				if !foundLicense {
					t.Errorf("no root license found for %s; review its licensing", module.Path)
				}
			}
		}
	}
	if len(checkedModules) == 0 {
		t.Fatal("no production modules checked")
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

func TestChunkDistributionComparison(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is required for shard balance regression tests")
	}
	output, err := exec.Command(nodePath, "--test", "testdata/chunk_distribution.test.js").CombinedOutput()
	if err != nil {
		t.Fatalf("shard balance regression tests failed: %v\n%s", err, output)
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

func TestResultsExitCode(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		statuses []string
		want     int
	}{
		{"passed", []string{"OK", "OK"}, 0},
		{"warning", []string{"OK", "WARN"}, 3},
		{"error", []string{"OK", "ERROR"}, 1},
		{"error-before-warning", []string{"ERROR", "WARN"}, 1},
		{"error-after-warning", []string{"WARN", "ERROR"}, 1},
		{"unknown-status", []string{"OK", "UNKNOWN"}, 1},
		{"missing-status", []string{""}, 1},
		{"lowercase", []string{"ok", "warn"}, 3},
		{"skipped-and-passed", []string{"SKIP", "OK"}, 0},
		{"all-skipped", []string{"SKIP"}, 3},
		{"empty", nil, 3},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var results []TaskResult
			for _, taskStatus := range testCase.statuses {
				results = append(results, TaskResult{Status: taskStatus})
			}
			if got := resultsExitCode(filterOutSkip(results)); got != testCase.want {
				t.Fatalf("exit code = %d, want %d", got, testCase.want)
			}
		})
	}
}

func TestCLIProgress(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper uses a POSIX shell")
	}
	tempDir := t.TempDir()
	binaryPath := filepath.Join(tempDir, "migration-cutover-readiness-check")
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
if [ -n "${FAKE_RESULT-}" ]; then
	printf '%s\n' "$FAKE_RESULT"
else
	printf '{"task":"fake","status":"%s","message":"completed"}\n' "${FAKE_STATUS-OK}"
fi
exit "${FAKE_EXIT_CODE:-0}"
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
			runDir := t.TempDir()
			reportPath := filepath.Join(runDir, outputDirectory, appName+"_report.json")
			args := []string{"--mongosh-path", helperPath}
			expectedMode := "mongosync-precommit"
			if testCase.strict {
				args = append(args, "--strict")
				expectedMode = "strict"
			}
			if noProgress {
				args = append(args, "--no-progress")
			}
			command := exec.Command(binaryPath, args...)
			command.Dir = runDir
			command.Env = append(os.Environ(), "EXPECTED_INDEX_MODE="+expectedMode)
			var stderr bytes.Buffer
			command.Stderr = &stderr
			stdout, err := command.Output()
			if err != nil {
				t.Fatalf("run CLI: %v\n%s", err, stderr.String())
			}
			if len(stdout) != 0 {
				t.Fatalf("stdout must be empty: %s", stdout)
			}
			if !strings.Contains(stderr.String(), "applicable checks passed") {
				t.Fatalf("missing verdict on stderr: %q", stderr.String())
			}
			if noProgress {
				if strings.Contains(stderr.String(), "RUNNING") || strings.Contains(stderr.String(), "[1/") {
					t.Fatalf("--no-progress printed task progress: %q", stderr.String())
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
	for _, testCase := range []struct {
		name       string
		status     string
		childExit  string
		wantExit   int
		wantStatus string
	}{
		{"passed", "OK", "0", 0, "OK"},
		{"warnings", "WARN", "0", 3, "WARN"},
		{"errors", "ERROR", "0", 1, "ERROR"},
		{"all-skipped", "SKIP", "0", 3, ""},
		{"child-failure", "OK", "7", 1, "ERROR"},
		{"unknown-status", "UNKNOWN", "0", 1, "ERROR"},
		{"missing-status", "", "0", 1, "ERROR"},
		{"normalized-status", " warn ", "0", 3, "WARN"},
	} {
		t.Run("verdict/"+testCase.name, func(t *testing.T) {
			runDir := t.TempDir()
			outputDir := filepath.Join(runDir, outputDirectory)
			reportPath := filepath.Join(outputDir, appName+"_report.json")
			csvPath := filepath.Join(outputDir, "summary.csv")
			markdownPath := filepath.Join(outputDir, "summary.md")
			command := exec.Command(binaryPath, "--mongosh-path", helperPath, "--no-progress")
			command.Dir = runDir
			command.Env = append(os.Environ(), "EXPECTED_INDEX_MODE=mongosync-precommit", "FAKE_STATUS="+testCase.status, "FAKE_EXIT_CODE="+testCase.childExit)
			output, err := command.CombinedOutput()
			if err != nil {
				if _, ok := err.(*exec.ExitError); !ok {
					t.Fatalf("execute CLI: %v", err)
				}
			}
			if got := command.ProcessState.ExitCode(); got != testCase.wantExit {
				t.Fatalf("exit code = %d, want %d\n%s", got, testCase.wantExit, output)
			}
			data, err := os.ReadFile(reportPath)
			if err != nil {
				t.Fatal(err)
			}
			var report JSONReport
			if err := json.Unmarshal(data, &report); err != nil {
				t.Fatal(err)
			}
			wantCount := len(tasks)
			if testCase.status == "SKIP" {
				wantCount = 0
				if !strings.Contains(string(output), "readiness could not be determined") || strings.Contains(string(output), "checks passed") {
					t.Fatalf("misleading skipped verdict: %s", output)
				}
			}
			if len(report.Results) != wantCount {
				t.Fatalf("report has %d results, want %d", len(report.Results), wantCount)
			}
			for _, result := range report.Results {
				if result.Status != testCase.wantStatus {
					t.Fatalf("task status = %q, want %q", result.Status, testCase.wantStatus)
				}
				if testCase.childExit == "0" && result.Raw != "" {
					t.Fatal("parsed task JSON must not be duplicated in raw")
				}
				if testCase.childExit != "0" && result.Raw == "" {
					t.Fatal("failed subprocess output must remain available for diagnostics")
				}
				if testCase.name == "unknown-status" && strings.Contains(result.Message, testCase.status) {
					t.Fatal("invalid-status diagnostic must not echo the untrusted status value")
				}
			}
			if data, err := os.ReadFile(csvPath); err != nil || !bytes.HasPrefix(data, []byte("task,status,message")) {
				t.Fatalf("CSV report was not written: %v", err)
			}
			if data, err := os.ReadFile(markdownPath); err != nil || !bytes.HasPrefix(data, []byte("# migration-cutover-readiness-check Report")) || !bytes.Contains(output, []byte(filepath.Join(outputDirectory, "summary.md"))) {
				t.Fatalf("Markdown report was not written or linked: %v", err)
			}
			if data, err := os.ReadFile(filepath.Join(outputDir, appName+".log")); err != nil || !bytes.Contains(data, []byte("done")) {
				t.Fatalf("completion was not logged: %v", err)
			}
		})
	}
	for _, testCase := range []struct {
		name     string
		existing bool
		status   string
		wantExit int
	}{
		{"new", false, "OK", 0},
		{"existing", true, "OK", 0},
		{"warning", false, "WARN", 3},
	} {
		t.Run("output-directory/"+testCase.name, func(t *testing.T) {
			runDir := filepath.Join(t.TempDir(), "working directory")
			if err := os.Mkdir(runDir, 0o700); err != nil {
				t.Fatal(err)
			}
			outputDir := filepath.Join(runDir, outputDirectory)
			reportName := appName + "_report.json"
			if testCase.existing {
				if err := os.Mkdir(outputDir, 0o700); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{reportName, "summary.md", "summary.csv", "index_details.md", appName + ".log"} {
					if err := os.WriteFile(filepath.Join(outputDir, name), []byte("previous output\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			csvPath := filepath.Join(runDir, "index_details.csv")
			const previousCSV = "existing CSV report\n"
			if err := os.WriteFile(csvPath, []byte(previousCSV), 0o600); err != nil {
				t.Fatal(err)
			}
			payload, err := json.Marshal(TaskResult{Task: "index_count_compare", Status: testCase.status, Message: "Expected migration differences.", Data: map[string]any{
				"summary": map[string]any{"expectedMongosyncDifferences": 1},
				"quickSummary": []any{map[string]any{
					"ns": "application.orders", "assessment": "EXPECTED", "sourceCount": 1, "destinationCount": 2,
					"expectedDifferenceCount": 1, "expectedIndexNames": []any{"_mongosync_dummy_shard_key_index"},
					"expectedReasons": []any{"Removed during commit. Do not drop manually."},
				}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			command := exec.Command(binaryPath, "--mongosh-path", helperPath, "--no-progress")
			command.Dir = runDir
			command.Env = append(os.Environ(), "EXPECTED_INDEX_MODE=mongosync-precommit", "FAKE_RESULT="+string(payload), "FAKE_EXIT_CODE=0")
			var stderr bytes.Buffer
			command.Stderr = &stderr
			stdout, err := command.Output()
			if err != nil {
				if _, ok := err.(*exec.ExitError); !ok {
					t.Fatalf("execute CLI: %v", err)
				}
			}
			if command.ProcessState.ExitCode() != testCase.wantExit || len(stdout) != 0 {
				t.Fatalf("exit = %d, want %d; stdout bytes = %d; stderr = %s", command.ProcessState.ExitCode(), testCase.wantExit, len(stdout), stderr.String())
			}
			if info, err := os.Stat(outputDir); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
				t.Fatalf("private output directory was not created: %v", err)
			}
			for _, name := range []string{reportName, "summary.md", "summary.csv", "index_details.md", appName + ".log"} {
				outputPath := filepath.Join(outputDir, name)
				info, err := os.Stat(outputPath)
				if err != nil || info.Mode().Perm() != privateFileMode {
					t.Fatalf("missing or non-private output %s: %v", outputPath, err)
				}
				displayPath := filepath.Join(outputDirectory, name)
				if !strings.Contains(stderr.String(), displayPath) {
					t.Fatalf("output path %q was not linked: %s", displayPath, stderr.String())
				}
				if _, err := os.Stat(filepath.Join(runDir, name)); !os.IsNotExist(err) {
					t.Fatalf("output %s escaped the automatic directory: %v", name, err)
				}
			}
			if data, err := os.ReadFile(filepath.Join(outputDir, reportName)); err != nil || !json.Valid(data) {
				t.Fatalf("JSON report was not written: %v", err)
			}
			if testCase.existing {
				if data, err := os.ReadFile(filepath.Join(outputDir, appName+".log")); err != nil || !bytes.HasPrefix(data, []byte("previous output\n")) {
					t.Fatalf("existing log was not preserved: %v", err)
				}
			}
			contents, err := os.ReadFile(filepath.Join(outputDir, "index_details.md"))
			if err != nil || !bytes.HasPrefix(contents, []byte("# Index Details\n")) || !bytes.Contains(contents, []byte("| application.orders | EXPECTED | 1 / 2 |")) {
				t.Fatalf("automatic index Markdown report is incorrect: %v\n%s", err, contents)
			}
			if contents, err := os.ReadFile(csvPath); err != nil || string(contents) != previousCSV {
				t.Fatalf("existing CSV report was changed: %v", err)
			}
		})
	}
	for _, removedFlag := range []string{"--out", "--summary-out", "--csv-out"} {
		t.Run("removed-output-flag/"+removedFlag, func(t *testing.T) {
			runDir := t.TempDir()
			outputDir := filepath.Join(runDir, outputDirectory)
			if err := os.Mkdir(outputDir, 0o700); err != nil {
				t.Fatal(err)
			}
			previousFiles := []string{appName + "_report.json", "index_details.md", appName + ".log", "summary.md", "summary.csv"}
			for _, name := range previousFiles {
				if err := os.WriteFile(filepath.Join(outputDir, name), []byte("previous output\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			command := exec.Command(binaryPath, "--mongosh-path", helperPath, "--no-progress", removedFlag, "ignored")
			command.Dir = runDir
			output, err := command.CombinedOutput()
			if exitError, ok := err.(*exec.ExitError); !ok || exitError.ExitCode() != 2 || !bytes.Contains(output, []byte("flag provided but not defined")) {
				t.Fatalf("removed flag was not rejected: %v\n%s", err, output)
			}
			for _, name := range previousFiles {
				if contents, err := os.ReadFile(filepath.Join(outputDir, name)); err != nil || string(contents) != "previous output\n" {
					t.Fatalf("existing output %s changed: %v", name, err)
				}
			}
		})
	}
	t.Run("blocked-output-directory", func(t *testing.T) {
		runDir := t.TempDir()
		blockedPath := filepath.Join(runDir, outputDirectory)
		if err := os.WriteFile(blockedPath, []byte("previous output\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		command := exec.Command(binaryPath, "--mongosh-path", helperPath, "--no-progress")
		command.Dir = runDir
		output, err := command.CombinedOutput()
		if exitError, ok := err.(*exec.ExitError); !ok || exitError.ExitCode() != 1 || !bytes.Contains(output, []byte("ERROR creating output directory")) {
			t.Fatalf("blocked directory was not reported: %v\n%s", err, output)
		}
		entries, err := os.ReadDir(runDir)
		if err != nil || len(entries) != 1 {
			t.Fatalf("blocked directory left unexpected output: %v", err)
		}
		if contents, err := os.ReadFile(blockedPath); err != nil || string(contents) != "previous output\n" {
			t.Fatalf("blocked directory's existing file was changed: %v", err)
		}
	})
	for _, variant := range []string{"json", "summary", "markdown", "per-namespace", "quick-summary"} {
		t.Run("output-failure/"+variant, func(t *testing.T) {
			runDir := t.TempDir()
			outputDir := filepath.Join(runDir, outputDirectory)
			if err := os.Mkdir(outputDir, 0o700); err != nil {
				t.Fatal(err)
			}
			reportPath := filepath.Join(outputDir, appName+"_report.json")
			args := []string{"--mongosh-path", helperPath, "--no-progress"}
			blockedPath := filepath.Join(outputDir, "index_details.md")
			expectedLog := "write index details markdown failed"
			result := TaskResult{Task: "fake", Status: "OK", Message: "completed"}
			if variant == "json" {
				blockedPath = reportPath
				expectedLog = "write json failed"
			} else if variant == "markdown" {
				blockedPath = filepath.Join(outputDir, "summary.md")
				expectedLog = "write summary markdown failed"
			} else if variant == "summary" {
				blockedPath = filepath.Join(outputDir, "summary.csv")
				expectedLog = "write summary csv failed"
			} else {
				data := map[string]any{"summary": map[string]any{"totalMissingIndexes": 1}}
				if variant == "per-namespace" {
					data["perNamespace"] = map[string]any{"application.orders": map[string]any{"missingOnDestination": []any{"missing_index"}}}
				} else {
					data["quickSummary"] = []any{map[string]any{"ns": "application.orders", "missingCount": 1, "missingSample": []any{"missing_index"}}}
				}
				result = TaskResult{Task: "index_count_compare", Status: "WARN", Message: "index mismatch", Data: data}
			}
			if err := os.Mkdir(blockedPath, 0o700); err != nil {
				t.Fatal(err)
			}
			payload, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			command := exec.Command(binaryPath, args...)
			command.Dir = runDir
			command.Env = append(os.Environ(), "EXPECTED_INDEX_MODE=mongosync-precommit", "FAKE_RESULT="+string(payload), "FAKE_EXIT_CODE=0")
			output, err := command.CombinedOutput()
			if exitError, ok := err.(*exec.ExitError); !ok || exitError.ExitCode() != 1 {
				t.Fatalf("output failure did not exit 1: %v\n%s", err, output)
			}
			if strings.Contains(string(output), "checks passed") || !strings.Contains(string(output), filepath.Base(blockedPath)) {
				t.Fatalf("output failure was not reported clearly: %s", output)
			}
			if variant != "json" {
				if data, err := os.ReadFile(reportPath); err != nil || !json.Valid(data) {
					t.Fatalf("JSON report should precede the output failure: %v", err)
				}
			}
			logOutput, err := os.ReadFile(filepath.Join(outputDir, appName+".log"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(logOutput, []byte(expectedLog)) || bytes.Contains(logOutput, []byte("printed terminal verdict")) || bytes.Contains(logOutput, []byte("wrote index details markdown")) {
				t.Fatalf("output failure was logged as success: %s", logOutput)
			}
			if got, want := bytes.Contains(logOutput, []byte("wrote summary markdown")), variant != "json" && variant != "markdown"; got != want {
				t.Fatalf("incorrect Markdown completion state: %s", logOutput)
			}
			if got, want := bytes.Contains(logOutput, []byte("wrote summary csv")), variant == "per-namespace" || variant == "quick-summary"; got != want {
				t.Fatalf("incorrect CSV completion state: %s", logOutput)
			}
		})
	}
	for _, taskStatus := range []string{"OK", "WARN", "ERROR", "SKIP"} {
		t.Run("default-json-file/"+taskStatus, func(t *testing.T) {
			command := exec.Command(binaryPath, "--mongosh-path", helperPath, "--no-progress")
			command.Dir = t.TempDir()
			command.Env = append(os.Environ(), "EXPECTED_INDEX_MODE=mongosync-precommit", "FAKE_STATUS="+taskStatus, "FAKE_EXIT_CODE=0")
			var stderr bytes.Buffer
			command.Stderr = &stderr
			stdout, err := command.Output()
			if err != nil {
				if _, ok := err.(*exec.ExitError); !ok {
					t.Fatalf("execute CLI: %v", err)
				}
			}
			if len(stdout) != 0 {
				t.Fatalf("default output must not write JSON to stdout: %s", stdout)
			}
			outputDir := filepath.Join(command.Dir, "cutover-readiness-output")
			data, err := os.ReadFile(filepath.Join(outputDir, appName+"_report.json"))
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"summary.md", "summary.csv", appName + ".log"} {
				info, err := os.Stat(filepath.Join(outputDir, name))
				if err != nil || info.Mode().Perm() != privateFileMode {
					t.Fatalf("missing or non-private automatic output %s: %v", name, err)
				}
			}
			var report JSONReport
			if err := json.Unmarshal(data, &report); err != nil {
				t.Fatalf("default file is not a standalone JSON report: %v", err)
			}
			wantCount := len(tasks)
			if taskStatus == "SKIP" {
				wantCount = 0
			}
			if len(report.Results) != wantCount || report.MigrationCutoverReadinessCheckVersion != appVersion {
				t.Fatalf("unexpected report: %+v", report)
			}
			if got, want := command.ProcessState.ExitCode(), resultsExitCode(report.Results); got != want {
				t.Fatalf("exit code = %d, want %d", got, want)
			}
			if !strings.Contains(stderr.String(), "JSON") {
				t.Fatalf("human summary missing from stderr: %q", stderr.String())
			}
		})
	}
	help, err := exec.Command(binaryPath, "--help").CombinedOutput()
	if err != nil || !strings.Contains(string(help), "-strict") || strings.Contains(string(help), "-index-mode") {
		t.Fatalf("unexpected CLI help: %v\n%s", err, help)
	}
	for _, removedFlag := range []string{"-out", "-summary-out", "-csv-out"} {
		if strings.Contains(string(help), "\n  "+removedFlag) {
			t.Fatalf("removed output flag still advertised: %s", removedFlag)
		}
	}
	for _, args := range [][]string{
		{"--strict=invalid"}, {"--index-mode", "strict"},
		{"--warn-threshold", "NaN"}, {"--warn-threshold", "Inf"},
		{"--warn-threshold", "-Inf"}, {"--warn-threshold", "0"},
		{"--warn-threshold", "1"}, {"--exec-timeout", "-1s"},
		{"unexpected", "--strict"}, {"--strict", "unexpected"},
	} {
		command := exec.Command(binaryPath, append([]string{"--mongosh-path", helperPath}, args...)...)
		command.Dir = tempDir
		command.Env = append(os.Environ(), "EXPECTED_INDEX_MODE=mongosync-precommit")
		output, err := command.CombinedOutput()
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

type csvTestOutput struct {
	buffer     bytes.Buffer
	writeErr   error
	closeErr   error
	shortWrite bool
	writeCalls int
	closeCalls int
}

func (output *csvTestOutput) Write(data []byte) (int, error) {
	output.writeCalls++
	if output.closeCalls != 0 {
		return 0, os.ErrClosed
	}
	if output.writeErr != nil {
		return 0, output.writeErr
	}
	if output.shortWrite {
		return 0, nil
	}
	return output.buffer.Write(data)
}

func (output *csvTestOutput) Close() error {
	output.closeCalls++
	return output.closeErr
}

func TestFinishCSVPropagatesErrors(t *testing.T) {
	writeFailure := errors.New("CSV write failed")
	closeFailure := errors.New("CSV close failed")
	rowFailure := errors.New("CSV row rejected")
	for _, testCase := range []struct {
		name       string
		size       int
		writeErr   error
		closeErr   error
		rowErr     error
		shortWrite bool
	}{
		{name: "success", size: 16},
		{name: "buffered-write", size: 16, writeErr: writeFailure},
		{name: "immediate-write", size: 8192, writeErr: writeFailure},
		{name: "short-write", size: 16, shortWrite: true},
		{name: "close", size: 16, closeErr: closeFailure},
		{name: "write-and-close", size: 8192, writeErr: writeFailure, closeErr: closeFailure},
		{name: "row-and-close", size: 16, rowErr: rowFailure, closeErr: closeFailure},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			output := &csvTestOutput{writeErr: testCase.writeErr, closeErr: testCase.closeErr, shortWrite: testCase.shortWrite}
			writer := csv.NewWriter(output)
			value := strings.Repeat("value", testCase.size)
			writeErr := writer.Write([]string{value})
			if testCase.size < 4096 && (writeErr != nil || output.writeCalls != 0) {
				t.Fatal("small row must stay buffered until finalization")
			}
			if testCase.rowErr != nil {
				writeErr = testCase.rowErr
			}
			err := finishCSV(writer, output, writeErr)
			if output.closeCalls != 1 || output.writeCalls == 0 {
				t.Fatalf("output was not flushed before closing exactly once: writes=%d closes=%d", output.writeCalls, output.closeCalls)
			}
			for _, expected := range []error{testCase.writeErr, testCase.closeErr, testCase.rowErr} {
				if expected != nil && !errors.Is(err, expected) {
					t.Errorf("returned error %v does not include %v", err, expected)
				}
			}
			if testCase.shortWrite && !errors.Is(err, io.ErrShortWrite) {
				t.Fatalf("short write was not reported: %v", err)
			}
			if testCase.name == "success" {
				if err != nil || output.buffer.String() != value+"\n" {
					t.Fatalf("successful CSV was not fully written: %v", err)
				}
			}
		})
	}
}

func TestCSVWritersPreserveRecords(t *testing.T) {
	const sample = `field,"quoted"`
	for _, testCase := range []struct {
		name  string
		write func(string) error
		want  [][]string
	}{
		{"summary", func(path string) error {
			return writeSummaryCSV(path, []TaskResult{{Task: "task", Status: "WARN", Message: sample + "\nnext line"}})
		}, [][]string{{"task", "status", "message"}, {"task", "WARN", sample + " next line"}}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "report.csv")
			if err := testCase.write(path); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := csv.NewReader(bytes.NewReader(data)).ReadAll()
			if err != nil || !reflect.DeepEqual(rows, testCase.want) {
				t.Fatalf("CSV records = %#v, want %#v; error: %v", rows, testCase.want, err)
			}
			if err := testCase.write(t.TempDir()); err == nil {
				t.Fatal("writing CSV to a directory must fail")
			}
		})
	}
}

func TestIndexDetailsMarkdownIncludesExpectedDifferences(t *testing.T) {
	const indexName = "_mongosync_dummy_shard_key_index"
	const reason = `Expected temporary mongosync index, removed during "commit".`
	for _, format := range []string{"perNamespace", "quickSummary"} {
		for _, taskStatus := range []string{"OK", "WARN"} {
			t.Run(format+"/"+taskStatus, func(t *testing.T) {
				record := map[string]any{
					"ns":                      "application.orders",
					"sourceCount":             1,
					"destinationCount":        2,
					"assessment":              "EXPECTED",
					"expectedDifferenceCount": 1,
					"expectedIndexNames":      []any{indexName},
					"expectedReasons":         []any{reason},
				}
				data := map[string]any{"summary": map[string]any{"expectedMongosyncDifferences": 1}}
				if format == "perNamespace" {
					data[format] = map[string]any{"application.orders": record}
				} else {
					data[format] = []any{record}
				}
				path := filepath.Join(t.TempDir(), "index_details.md")
				results := []TaskResult{{Task: "index_count_compare", Status: taskStatus, Data: data}}
				wrote, err := maybeWriteIndexDetailsMarkdown(path, results)
				if err != nil || !wrote {
					t.Fatalf("expected differences were not exported: wrote=%v error=%v", wrote, err)
				}
				contents, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				for _, expected := range []string{"# Index Details\n", "| application.orders | EXPECTED | 1 / 2 | 0 | 0 |", "1 expected difference(s)", markdownCell(indexName), reason} {
					if !bytes.Contains(contents, []byte(expected)) {
						t.Errorf("index Markdown missing %q: %s", expected, contents)
					}
				}
				var terminal bytes.Buffer
				printTerminalSummary(&terminal, results, "report.json", "", "summary.md", wrote)
				if !strings.Contains(terminal.String(), "index_details.md") {
					t.Fatalf("terminal did not link the Markdown index details: %s", terminal.String())
				}
			})
		}
	}
}

func TestIndexDetailsMarkdownSkipsEmptyReports(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		results []TaskResult
	}{
		{"no-index-task", []TaskResult{{Task: "other", Status: "WARN"}}},
		{"matching-indexes", []TaskResult{{Task: "index_count_compare", Status: "OK", Data: map[string]any{"perNamespace": map[string]any{"application.orders": map[string]any{"assessment": "OK", "sourceCount": 1, "destinationCount": 1}}}}}},
		{"unavailable-catalog", []TaskResult{{Task: "index_count_compare", Status: "WARN", Data: map[string]any{"summary": map[string]any{"totalMissingIndexes": 1}}}}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "index_details.md")
			wrote, err := maybeWriteIndexDetailsMarkdown(path, testCase.results)
			if err != nil || wrote {
				t.Fatalf("empty index report should not be written: wrote=%v error=%v", wrote, err)
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("empty report created an output file: %v", err)
			}
		})
	}
}

func TestIndexDetailsMarkdownCatalogFormats(t *testing.T) {
	for _, format := range []string{"perNamespace", "quickSummary"} {
		t.Run(format, func(t *testing.T) {
			record := map[string]any{
				"ns": "application.orders", "assessment": "WARN", "sourceCount": 7, "destinationCount": 2,
				"missingCount": 6, "missingSample": []any{"missing|name\n<script>"}, "moreMissing": 5,
				"extraCount": 1, "extraSample": []any{"unexpected_index"},
				"missingOnDestination": []any{"missing|name\n<script>", "second", "third", "fourth", "fifth", "sixth"},
				"extraOnDestination":   []any{"unexpected_index"},
			}
			data := map[string]any{"summary": map[string]any{"totalMissingIndexes": 6, "totalExtraIndexesOnDestination": 1}}
			if format == "perNamespace" {
				data[format] = map[string]any{"application.orders": record}
			} else {
				data[format] = []any{record}
			}
			before, err := json.Marshal(data)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "index_details.md")
			wrote, err := maybeWriteIndexDetailsMarkdown(path, []TaskResult{{Task: "index_count_compare", Status: "WARN", Data: data}})
			if err != nil || !wrote {
				t.Fatalf("index details were not written: wrote=%v error=%v", wrote, err)
			}
			contents, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, expected := range []string{"| application.orders | WARN | 7 / 2 | 6: missing&#124;name<br>&lt;script&gt;", "1: unexpected&#95;index"} {
				if !bytes.Contains(contents, []byte(expected)) {
					t.Errorf("index Markdown missing %q: %s", expected, contents)
				}
			}
			if format == "quickSummary" && !bytes.Contains(contents, []byte("(+5 more)")) {
				t.Fatal("truncated names must remain explicit")
			}
			if format == "perNamespace" && !bytes.Contains(contents, []byte("sixth")) {
				t.Fatal("full namespace details must retain every index name")
			}
			after, err := json.Marshal(data)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("Markdown rendering changed the original JSON data")
			}
		})
	}
}

func TestSummaryMarkdownDetails(t *testing.T) {
	var results []TaskResult
	fixture := `[
		{"task":"chunk_distribution_compare","status":"WARN","message":"Two collections need review.","data":{"balanceNarrative":"Destination sizes, not missing documents.","guidance":"Wait until commit.","quickSummary":[
			{"ns":"crm.__counters","assessment":"IMBALANCED","shards":[{"shard":"shard-a","amount":"37 B","sharePercent":100},{"shard":"shard-b","amount":"0 B","sharePercent":0}],"targetPerShard":"18.5 B","explain":"100% deviation; limit 25%.","context":"One document cannot be split."},
			{"ns":"application.failed","assessment":"ERROR","explain":"collStats denied"}
		]}},
		{"task":"index_count_compare","status":"WARN","message":"One mismatch.","data":{"expectedDifferences":[{"namespace":"crm.accounts","kind":"temporaryOptions","destinationIndex":"domain_1","differences":[{"option":"unique","source":true,"destination":false}],"reason":"Restored during commit."}],"quickSummary":[
			{"ns":"crm.accounts","assessment":"EXPECTED","sourceCount":7,"destinationCount":8,"missingCount":0,"extraCount":0},
			{"ns":"application.orders","assessment":"WARN","sourceCount":2,"destinationCount":1,"missingCount":2,"missingSample":["customer_1"],"moreMissing":1,"extraCount":1,"extraSample":["unexpected_1"]},
			{"ns":"__mdb_internal_atlas.availability","assessment":"WARN","sourceCount":0,"destinationCount":1,"extraCount":1,"extraSample":["_id_"]}
		]}}
	]`
	if err := json.Unmarshal([]byte(fixture), &results); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := renderSummaryMarkdown(&output, results); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"## Overview", "## Shard Balance", "crm.&#95;&#95;counters", "shard-a: 37 B (100% of total)<br>shard-b: 0 B (0% of total)", "18.5 B", "100% deviation; limit 25%", "One document cannot be split", "application.failed", "collStats denied", "## Index Differences", "unique: true -&gt; false", "2: customer&#95;1 (+1 more)", "1: unexpected&#95;1", "Atlas service metadata", "does not authorize application cutover"} {
		if !strings.Contains(output.String(), expected) {
			t.Errorf("Markdown missing %q: %s", expected, output.String())
		}
	}
}

func TestSummaryMarkdownEscapingAndErrors(t *testing.T) {
	var output bytes.Buffer
	result := TaskResult{Task: "custom", Status: "WARN", Message: "pipe|line\n<script>unsafe</script> [link](target) `code` mongodb://user:secret@host/admin"}
	if err := renderSummaryMarkdown(&output, []TaskResult{result}); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"<script>", "[link]", "`code`", "secret", "pipe|line"} {
		if strings.Contains(output.String(), forbidden) {
			t.Fatalf("unescaped or sensitive text %q in Markdown", forbidden)
		}
	}
	if !strings.Contains(output.String(), "pipe&#124;line<br>&lt;script&gt;") {
		t.Fatalf("multiline Markdown cell was not escaped: %s", output.String())
	}
	writeFailure := errors.New("write failed")
	if err := renderSummaryMarkdown(&csvTestOutput{writeErr: writeFailure}, nil); !errors.Is(err, writeFailure) {
		t.Fatalf("write failure was lost: %v", err)
	}
	if err := renderSummaryMarkdown(&csvTestOutput{shortWrite: true}, nil); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short write was lost: %v", err)
	}
	if err := writeSummaryMarkdown(t.TempDir(), nil); err == nil {
		t.Fatal("writing Markdown to a directory must fail")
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
		filepath.Join(testDir, "index_details.md"),
		filepath.Join(testDir, "summary.md"),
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
	if err := writeIndexDetailsMarkdown(paths[2], TaskResult{Task: "index_count_compare", Status: "OK", Message: "done"}); err != nil {
		t.Fatal(err)
	}
	if err := writeSummaryMarkdown(paths[3], []TaskResult{{Task: "test", Status: "OK", Message: "done"}}); err != nil {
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
	input := "mongodb://user:primary-pass@example/admin?tlsCertificateKeyFilePassword=tls-pass&proxyPassword=proxy-pass&authMechanismProperties=SERVICE_NAME%3Amongodb%2CAWS_SESSION_TOKEN%3Daws-pass&applicationName=migration-cutover-readiness-check"
	got := sanitizeURI(input)
	for _, secret := range []string{"primary-pass", "tls-pass", "proxy-pass", "aws-pass"} {
		if strings.Contains(got, secret) {
			t.Fatalf("secret %q survived sanitization: %s", secret, got)
		}
	}
	for _, marker := range []string{"***:***@", "tlsCertificateKeyFilePassword=%2A%2A%2A", "proxyPassword=%2A%2A%2A", "AWS_SESSION_TOKEN%3D%2A%2A%2A", "applicationName=migration-cutover-readiness-check"} {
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

func TestRunScriptRedactsOutputBeforeTruncation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper uses a POSIX shell")
	}

	helperPath := filepath.Join(t.TempDir(), "fake-mongosh")
	helper := `#!/bin/sh
/bin/cat > /dev/null
printf '%s\n' "$FAKE_STDERR" >&2
case "$FAKE_MODE" in
  timeout) while :; do :; done ;;
  failed) exit 7 ;;
  empty) exit 0 ;;
  malformed) printf '%s\n' '{"task":"fake_task","status":}' ;;
	non-json|repl-error) printf '%s\n' "$FAKE_STDOUT" ;;
esac
`
	if err := os.WriteFile(helperPath, []byte(helper), 0o700); err != nil {
		t.Fatal(err)
	}
	const secretFragment = "SYNTHETIC_SECRET_"
	secret := strings.Repeat(secretFragment, 50)
	for _, credential := range []struct {
		name     string
		uri      string
		redacted string
	}{
		{"password", "mongodb://user:" + secret + "@example.invalid/admin", "***:***@"},
		{"session-token", "mongodb+srv://example.invalid/admin?authMechanismProperties=AWS_SESSION_TOKEN%3A" + secret, "AWS_SESSION_TOKEN%3A%2A%2A%2A"},
	} {
		for _, failure := range []struct {
			mode    string
			message string
		}{
			{"failed", "mongosh process failed"},
			{"empty", "mongosh produced no output"},
			{"malformed", "Failed to parse script JSON output"},
			{"non-json", "Script did not return JSON"},
			{"repl-error", "Script did not return JSON"},
			{"timeout", "Script timed out"},
		} {
			t.Run(credential.name+"/"+failure.mode, func(t *testing.T) {
				t.Setenv("FAKE_STDERR", strings.Repeat("diagnostic context ", 40)+credential.uri+"\nconnection failed")
				t.Setenv("FAKE_STDOUT", "connection failed: "+credential.uri)
				if failure.mode == "repl-error" {
					t.Setenv("FAKE_STDOUT", strings.Repeat("> \n", 15)+strings.Repeat("| ", 400)+"Uncaught \rMongoServerSelectionError: Server selection timed out after 30000 ms: "+credential.uri+"\n> ")
				}
				t.Setenv("FAKE_MODE", failure.mode)
				logPath := filepath.Join(t.TempDir(), "test.log")
				logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				logger := &TextLogger{f: logFile, Path: logPath}
				defer logger.Close()
				timeout := 5 * time.Second
				if failure.mode == "timeout" {
					timeout = time.Second
				}
				result := runScriptBody(logger, helperPath, "task.js", "", "", 0.25, timeout, nil, "strict")
				if result.Status != "ERROR" || !strings.HasPrefix(result.Message, failure.message) {
					t.Fatalf("unexpected result: %s: %s", result.Status, result.Message)
				}
				logOutput, err := os.ReadFile(logPath)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(result.Message, secretFragment) || strings.Contains(result.Raw, secretFragment) || strings.Contains(string(logOutput), secretFragment) {
					t.Fatal("credential fragment survived output sanitization")
				}
				if failure.mode == "repl-error" {
					preview, _, _ := strings.Cut(result.Message, " stderr: ")
					if !strings.Contains(preview, "Uncaught MongoServerSelectionError: Server selection timed out after 30000 ms") || !strings.Contains(preview, credential.redacted) {
						t.Fatalf("underlying shell error was hidden: %q", preview)
					}
					if strings.ContainsAny(preview, "\r\n") || strings.Contains(preview, "| |") {
						t.Fatalf("shell prompts obscured diagnostic: %q", preview)
					}
				}
				_, stderrTail, found := strings.Cut(result.Message, "stderr: ")
				if !found || !strings.HasPrefix(stderrTail, "...") || len(stderrTail) > 403 {
					t.Fatalf("stderr tail was not bounded: %q", stderrTail)
				}
				if !strings.Contains(stderrTail, credential.redacted) || !strings.HasSuffix(stderrTail, "connection failed") {
					t.Fatalf("stderr tail lost redaction markers or diagnostic context: %q", stderrTail)
				}
			})
		}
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
if [ "${MIGRATION_CUTOVER_READINESS_CHECK_SOURCE_URI+x}" = x ] || [ "${MIGRATION_CUTOVER_READINESS_CHECK_DEST_URI+x}" = x ]; then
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

	for _, testCase := range []struct {
		name   string
		source string
		dest   string
	}{
		{"multi-host", "mongodb://source-user:source-secret@first.example:27017,second.example:27018/application?authSource=admin&tls=true", "mongodb://dest-user:dest-secret@third.example:27017,fourth.example:27018/application?authSource=admin&tls=false"},
		{"srv", "mongodb+srv://source-user:source-secret@source.example/application?authSource=admin", "mongodb+srv://dest-user:dest-secret@destination.example/application?authSource=admin"},
		{"ipv6-to-srv", "mongodb://source-user:source-secret@[2001:db8::1]:27017,[2001:db8::2]:27018/application?tls=false", "mongodb+srv://dest-user:dest-secret@destination.example/application"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			result := runScript(logger, helperPath, taskPath, testCase.source, testCase.dest, 0.25, 5*time.Second)
			if result.Status != "OK" {
				t.Fatalf("URI delivery failed: %s", result.Status)
			}
			input, err := os.ReadFile(taskCapturePath)
			if err != nil {
				t.Fatal(err)
			}
			for variable, uri := range map[string]string{"SOURCE_URI": testCase.source, "DEST_URI": testCase.dest} {
				literal, err := json.Marshal(uri)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Contains(input, []byte("var "+variable+"="+string(literal)+";")) {
					t.Fatalf("%s was changed before stdin delivery", variable)
				}
			}
			arguments, err := os.ReadFile(argsPath)
			if err != nil {
				t.Fatal(err)
			}
			logs, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			for _, secret := range []string{"source-secret", "dest-secret"} {
				if bytes.Contains(arguments, []byte(secret)) || bytes.Contains(logs, []byte(secret)) {
					t.Fatal("credential leaked into child arguments or logs")
				}
			}
		})
	}

	t.Setenv("FAKE_MONGOSH_FAIL", "1")
	failed := runScript(logger, helperPath, taskPath, sourceURI, destURI, 0.25, 5*time.Second)
	if failed.Status != "ERROR" || !strings.Contains(failed.Message, "mongosh process failed") {
		t.Fatalf("non-zero mongosh exit was not reported as ERROR: %s: %s", failed.Status, failed.Message)
	}
}
