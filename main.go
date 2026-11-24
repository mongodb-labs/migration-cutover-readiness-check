package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	iofs "io/fs"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/schollz/progressbar/v3"
	"golang.org/x/term"
)

const appVersion = "0.9.0"
const appName = "migration-cutover-readiness-check"

const (
	sourceURIEnv = "MIGRATION_CUTOVER_READINESS_CHECK_SOURCE_URI"
	destURIEnv   = "MIGRATION_CUTOVER_READINESS_CHECK_DEST_URI"
)

// Task scripts are compiled into the binary so production runs cannot be
// redirected to a modified script directory at runtime.
//
//go:embed tasks/*.js
var embeddedTaskScripts embed.FS

type embeddedTask struct {
	path string
	body []byte
}

type TaskResult struct {
	Task       string      `json:"task"`
	Status     string      `json:"status"`
	Message    string      `json:"message"`
	Data       interface{} `json:"data,omitempty"`
	Raw        string      `json:"raw,omitempty"`
	ScriptFile string      `json:"scriptFile,omitempty"`
}
type JSONReport struct {
	MigrationCutoverReadinessCheckVersion string       `json:"migrationCutoverReadinessCheckVersion"`
	Results                               []TaskResult `json:"results"`
}

// ---------------- Logger (plain text) ----------------

type TextLogger struct {
	mu   sync.Mutex
	f    *os.File
	Path string
}

const privateFileMode = 0o600

func openPrivateFile(path string, flags int) (*os.File, error) {
	truncate := flags&os.O_TRUNC != 0
	flags &^= os.O_TRUNC
	f, err := os.OpenFile(path, flags, privateFileMode)
	if err != nil {
		return nil, err
	}
	// Creation modes do not change an existing file's permissions, so enforce
	// owner-only access even when a report or log is being reused.
	if runtime.GOOS != "windows" {
		if err := f.Chmod(privateFileMode); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	if truncate {
		if err := f.Truncate(0); err != nil {
			_ = f.Close()
			return nil, err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	return f, nil
}

func newTextLogger(path string) (*TextLogger, error) {
	f, err := openPrivateFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND)
	if err != nil {
		return nil, err
	}
	return &TextLogger{f: f, Path: path}, nil
}
func (l *TextLogger) Close() error { l.mu.Lock(); defer l.mu.Unlock(); return l.f.Close() }
func (l *TextLogger) log(level, msg string, fields map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	ts := time.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00")
	kv := ""
	if len(fields) > 0 {
		keys := make([]string, 0, len(fields))
		for k := range fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%s", k, kvEscape(fields[k])))
		}
		kv = " " + strings.Join(parts, " ")
	}
	line := fmt.Sprintf("%s %-5s %s%s\n", ts, strings.ToUpper(level), msg, kv)
	l.f.WriteString(line)
}
func kvEscape(v any) string {
	s := fmt.Sprintf("%v", v)
	if strings.ContainsAny(s, " \t") {
		return fmt.Sprintf("%q", s)
	}
	return s
}
func (l *TextLogger) Info(msg string, f map[string]any)  { l.log("INFO", msg, f) }
func (l *TextLogger) Debug(msg string, f map[string]any) { l.log("DEBUG", msg, f) }
func (l *TextLogger) Warn(msg string, f map[string]any)  { l.log("WARN", msg, f) }
func (l *TextLogger) Error(msg string, f map[string]any) { l.log("ERROR", msg, f) }

func runTaskWithProgress(writer io.Writer, interactive bool, completed, total int, scriptPath string, run func() TaskResult) TaskResult {
	started := time.Now()
	taskName := strings.TrimSuffix(filepath.Base(scriptPath), filepath.Ext(scriptPath))
	frames := []string{"|", "/", "-", "\\"}
	frame := 0
	interval := 30 * time.Second
	var bar *progressbar.ProgressBar
	if interactive {
		interval = 250 * time.Millisecond
		bar = progressbar.NewOptions(total,
			progressbar.OptionSetWriter(writer),
			progressbar.OptionSetWidth(10),
			progressbar.OptionShowCount(),
			progressbar.OptionSetPredictTime(false),
			progressbar.OptionSetElapsedTime(false),
		)
	}
	elapsed := func() time.Duration { return time.Since(started).Round(time.Second) }
	render := func() {
		if bar != nil {
			bar.Describe(fmt.Sprintf("%s %s (%s)", frames[frame%len(frames)], taskName, elapsed()))
			_ = bar.Set(completed)
		} else {
			fmt.Fprintf(writer, "[%d/%d] RUNNING %s (%s elapsed)\n", completed+1, total, taskName, elapsed())
		}
		frame++
	}
	render()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	resultCh := make(chan TaskResult, 1)
	go func() { resultCh <- run() }()
	for {
		select {
		case <-ticker.C:
			render()
		case result := <-resultCh:
			if bar != nil {
				_ = bar.Clear()
			}
			fmt.Fprintf(writer, "[%d/%d] %-5s %s (%s)\n", completed+1, total, strings.ToUpper(result.Status), taskName, elapsed())
			return result
		}
	}
}

// ---------------- Helpers ----------------

func sanitizeURI(u string) string {
	parsed, err := url.Parse(u)
	if err != nil {
		return sanitizeURIFallback(u)
	}
	if parsed.User != nil {
		parsed.User = url.UserPassword("***", "***")
	}
	if err := redactSensitiveQuery(parsed); err != nil {
		return sanitizeURIFallback(u)
	}
	// url.URL escapes asterisks in userinfo; retain the established readable
	// marker while keeping the credentials fully redacted.
	return strings.Replace(parsed.String(), "%2A%2A%2A:%2A%2A%2A@", "***:***@", 1)
}

func normalizeSensitiveName(s string) string {
	s = strings.ToLower(s)
	s = strings.ReplaceAll(s, "_", "")
	s = strings.ReplaceAll(s, "-", "")
	return s
}

func redactAuthMechanismProperties(value string) string {
	parts := strings.Split(value, ",")
	for i, part := range parts {
		sep := strings.IndexAny(part, "=:")
		if sep == -1 {
			continue
		}
		name := strings.TrimSpace(part[:sep])
		normalized := normalizeSensitiveName(name)
		if normalized == "awssessiontoken" || normalized == "tlscertificatekeyfilepassword" || normalized == "proxypassword" {
			parts[i] = part[:sep+1] + "***"
		}
	}
	return strings.Join(parts, ",")
}

func redactSensitiveQuery(parsed *url.URL) error {
	if parsed.RawQuery == "" {
		return nil
	}
	values, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		return err
	}
	changed := false
	for key, entries := range values {
		normalized := normalizeSensitiveName(key)
		switch normalized {
		case "tlscertificatekeyfilepassword", "proxypassword", "awssessiontoken":
			values[key] = []string{"***"}
			changed = true
		case "authmechanismproperties":
			for i, entry := range entries {
				redacted := redactAuthMechanismProperties(entry)
				if redacted != entry {
					values[key][i] = redacted
					changed = true
				}
			}
		}
	}
	if changed {
		parsed.RawQuery = values.Encode()
	}
	return nil
}

func sanitizeURIFallback(u string) string {
	q := strings.IndexByte(u, '?')
	sanitized := u
	if q >= 0 {
		sanitized = u[:q]
	}
	i := strings.Index(sanitized, "://")
	if i == -1 {
		if q >= 0 {
			return sanitized + "?REDACTED_QUERY"
		}
		return sanitized
	}
	j := strings.Index(sanitized[i+3:], "@")
	if j == -1 {
		if q >= 0 {
			return sanitized + "?REDACTED_QUERY"
		}
		return sanitized
	}
	sanitized = sanitized[:i+3] + "***:***@" + sanitized[i+3+j+1:]
	if q >= 0 {
		return sanitized + "?REDACTED_QUERY"
	}
	return sanitized
}
func readURIFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("not a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("permissions must be owner-only (0600 or stricter); got %04o", info.Mode().Perm())
	}
	bs, err := io.ReadAll(f)
	if err != nil {
		return "", err
	}
	uri := strings.TrimSpace(string(bs))
	if uri == "" {
		return "", fmt.Errorf("file is empty")
	}
	return uri, nil
}

func resolveURI(filePath, envName string) (string, string, error) {
	envValue, envSet := os.LookupEnv(envName)
	if filePath != "" && envSet {
		return "", "", fmt.Errorf("use either the URI file or %s, not both", envName)
	}
	if filePath != "" {
		uri, err := readURIFile(filePath)
		if err != nil {
			return "", "", fmt.Errorf("read %s: %w", filePath, err)
		}
		return uri, "file", nil
	}
	if envSet {
		if strings.TrimSpace(envValue) == "" {
			return "", "", fmt.Errorf("%s is set but empty", envName)
		}
		return envValue, "environment", nil
	}
	return "", "unset", nil
}

func environmentWithout(env []string, names ...string) []string {
	blocked := make(map[string]struct{}, len(names))
	for _, name := range names {
		blocked[name] = struct{}{}
	}
	out := make([]string, 0, len(env))
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if _, found := blocked[name]; found {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func resolveMongoshPath(requested string) (string, error) {
	return exec.LookPath(requested)
}

// Matches mongodb:// or mongodb+srv:// URIs embedded anywhere in free-form text
// (e.g. inside task error messages echoed back from mongosh). Used to scrub
// credentials before persisting task output to logs, JSON, or CSV.
var embeddedURIRe = regexp.MustCompile(`mongodb(?:\+srv)?://[^\s"']+`)

func scrubURIs(s string) string {
	if s == "" {
		return s
	}
	return embeddedURIRe.ReplaceAllStringFunc(s, sanitizeURI)
}

func scrubValue(v any) any {
	switch value := v.(type) {
	case string:
		return scrubURIs(value)
	case []any:
		for i := range value {
			value[i] = scrubValue(value[i])
		}
	case map[string]any:
		for key, entry := range value {
			value[key] = scrubValue(entry)
		}
	}
	return v
}
func readEmbeddedTasks() ([]embeddedTask, error) {
	paths, err := iofs.Glob(embeddedTaskScripts, "tasks/*.js")
	if err != nil {
		return nil, err
	}
	tasks := make([]embeddedTask, 0, len(paths))
	for _, path := range paths {
		body, err := embeddedTaskScripts.ReadFile(path)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, embeddedTask{path: path, body: body})
	}
	return tasks, nil
}
func writeJSON(path string, v any) error {
	if path == "" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}
	bs, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	f, err := openPrivateFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC)
	if err != nil {
		return err
	}
	defer f.Close()
	n, err := io.Copy(f, bytes.NewReader(bs))
	if err != nil {
		return err
	}
	if n != int64(len(bs)) {
		return io.ErrShortWrite
	}
	return nil
}
func dig(m any, keys ...string) any {
	cur := m
	for _, k := range keys {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = obj[k]
	}
	return cur
}
func toInt(v any) int {
	switch t := v.(type) {
	case int:
		return t
	case int64:
		return int(t)
	case float64:
		return int(t)
	case json.Number:
		i, _ := t.Int64()
		return int(i)
	default:
		return 0
	}
}
func itoaInt(v any) string {
	switch t := v.(type) {
	case int:
		return fmt.Sprintf("%d", t)
	case int64:
		return fmt.Sprintf("%d", t)
	case float64:
		return fmt.Sprintf("%d", int(t))
	case json.Number:
		i, _ := t.Int64()
		return fmt.Sprintf("%d", i)
	default:
		return "0"
	}
}

// --------- JSON extraction from noisy stdout ----------

func extractFirstJSONObject(s string) string {
	start := strings.IndexByte(s, '{')
	if start == -1 {
		return ""
	}
	inStr := false
	esc := false
	depth := 0
	for i := start; i < len(s); i++ {
		ch := s[i]
		if inStr {
			if esc {
				esc = false
				continue
			}
			if ch == '\\' {
				esc = true
				continue
			}
			if ch == '"' {
				inStr = false
			}
			continue
		}
		switch ch {
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[start : i+1]
			}
		}
	}
	return ""
}

// ---------------- Script execution -------------------

// Per-script timeout defaults. Catalog-scanning checks legitimately take much
// longer than the global default on large clusters (10k+ collections, deep
// chunk topology). Used only when the user did NOT pass --exec-timeout
// explicitly; an explicit flag value overrides every entry here.
var perScriptTimeout = map[string]time.Duration{
	"index_count.js":        60 * time.Minute, // getIndexes per collection across all databases
	"chunk_distribution.js": 20 * time.Minute, // config.chunks aggregation + collStats per ns
}

// tailString returns the last n characters of s, prefixed with "..." if truncated.
func tailString(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return "..." + s[len(s)-n:]
}

func runScript(l *TextLogger, mongoshPath, scriptPath, sourceURI, destURI string, warnThreshold float64, execTimeout time.Duration) TaskResult {
	scriptBody, err := os.ReadFile(scriptPath)
	if err != nil {
		tr := TaskResult{
			Task:       filepath.Base(scriptPath),
			Status:     "ERROR",
			Message:    "Failed to read task script: " + err.Error(),
			ScriptFile: filepath.Base(scriptPath),
		}
		l.Error("read script failed", map[string]any{"file": scriptPath, "error": err.Error()})
		return tr
	}
	return runScriptBody(l, mongoshPath, scriptPath, sourceURI, destURI, warnThreshold, execTimeout, scriptBody, "mongosync-precommit")
}

func runScriptBody(l *TextLogger, mongoshPath, scriptPath, sourceURI, destURI string, warnThreshold float64, execTimeout time.Duration, scriptBody []byte, indexMode string) TaskResult {
	// JSON-marshal URIs so any character (quotes, backslashes, unicode) becomes a
	// strictly valid JS string literal — safer than fmt's %q for cross-language
	// quoting.
	srcLit, _ := json.Marshal(sourceURI)
	dstLit, _ := json.Marshal(destURI)
	indexModeLit, _ := json.Marshal(indexMode)
	// Use var because task scripts may declare the injected globals themselves.
	// In particular, chunk_distribution.js has a top-level var WARN_THRESHOLD.
	bootstrap := fmt.Sprintf(`var SOURCE_URI=%s; var DEST_URI=%s; var WARN_THRESHOLD=%v; var INDEX_COMPARISON_MODE=%s;`, srcLit, dstLit, warnThreshold, indexModeLit)
	// execTimeout == 0 means "no timeout" — use a plain cancellable context so
	// the process is only torn down when this function returns.
	var ctx context.Context
	var cancel context.CancelFunc
	if execTimeout > 0 {
		ctx, cancel = context.WithTimeout(context.Background(), execTimeout)
	} else {
		ctx, cancel = context.WithCancel(context.Background())
	}
	defer cancel()
	cmd := exec.CommandContext(ctx, mongoshPath, "--nodb", "--quiet", "--norc")
	cmd.Env = environmentWithout(os.Environ(), sourceURIEnv, destURIEnv)
	cmd.Stdin = io.MultiReader(strings.NewReader(bootstrap+"\n"), bytes.NewReader(scriptBody))
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &outBuf, &errBuf

	runErr := cmd.Run()
	timedOut := ctx.Err() == context.DeadlineExceeded

	rawOut := strings.TrimSpace(outBuf.String())
	stderrTail := tailString(scrubURIs(errBuf.String()), 400)

	tr := TaskResult{ScriptFile: filepath.Base(scriptPath)}

	if timedOut {
		tr = TaskResult{
			Task:       filepath.Base(scriptPath),
			Status:     "ERROR",
			Message:    fmt.Sprintf("Script timed out after %s.", execTimeout),
			ScriptFile: filepath.Base(scriptPath),
		}
		if stderrTail != "" {
			tr.Message += " stderr: " + stderrTail
		}
		l.Error("script timeout", map[string]any{"file": scriptPath, "timeout": execTimeout.String()})
		return tr
	}

	if runErr != nil {
		msg := "mongosh process failed: " + runErr.Error()
		if stderrTail != "" {
			msg += "; stderr: " + stderrTail
		}
		tr = TaskResult{
			Task:       filepath.Base(scriptPath),
			Status:     "ERROR",
			Message:    msg,
			ScriptFile: filepath.Base(scriptPath),
			Raw:        rawOut,
		}
	} else if rawOut != "" {
		payload := extractFirstJSONObject(rawOut)
		if payload == "" {
			lines := strings.Split(rawOut, "\n")
			for i := len(lines) - 1; i >= 0; i-- {
				line := strings.TrimSpace(lines[i])
				if strings.HasPrefix(line, "{") {
					payload = line
					break
				}
			}
		}
		if payload != "" {
			dec := json.NewDecoder(strings.NewReader(payload))
			dec.UseNumber()
			if err := dec.Decode(&tr); err != nil {
				msg := "Failed to parse script JSON output: " + err.Error()
				if stderrTail != "" {
					msg += " stderr: " + stderrTail
				}
				tr = TaskResult{Task: filepath.Base(scriptPath), Status: "ERROR",
					Message: msg, ScriptFile: filepath.Base(scriptPath), Raw: payload}
			} else {
				tr.Raw = ""
			}
		} else {
			snippet := scrubURIs(rawOut)
			if len(snippet) > 200 {
				snippet = snippet[:200] + "..."
			}
			msg := "Script did not return JSON. First bytes: " + snippet
			if stderrTail != "" {
				msg += " stderr: " + stderrTail
			}
			tr = TaskResult{Task: filepath.Base(scriptPath), Status: "ERROR",
				Message: msg, ScriptFile: filepath.Base(scriptPath), Raw: rawOut}
		}
	} else {
		msg := "mongosh produced no output"
		if runErr != nil {
			msg += "; process failed: " + runErr.Error()
		}
		if stderrTail != "" {
			msg += "; stderr: " + stderrTail
		}
		tr = TaskResult{Task: filepath.Base(scriptPath), Status: "ERROR",
			Message: msg, ScriptFile: filepath.Base(scriptPath)}
	}

	tr.Status = strings.ToUpper(strings.TrimSpace(tr.Status))
	switch tr.Status {
	case "OK", "WARN", "ERROR", "SKIP":
	default:
		tr.Message = "Script returned an invalid or missing status; expected OK, WARN, ERROR, or SKIP."
		tr.Status = "ERROR"
	}
	if tr.Task == "" {
		tr.Task = filepath.Base(scriptPath)
	}

	// Scrub any embedded mongodb:// URIs (e.g. echoed back inside connection
	// errors from mongosh) before persisting to logs/JSON/CSV.
	tr.Message = scrubURIs(tr.Message)
	tr.Raw = scrubURIs(tr.Raw)
	tr.Data = scrubValue(tr.Data)

	// If SKIP -> do not log anything about this task (per requirement)
	if strings.ToUpper(tr.Status) == "SKIP" {
		return tr
	}

	l.Info("run script", map[string]any{"file": scriptPath})
	switch strings.ToUpper(tr.Status) {
	case "OK":
		l.Info("task result", map[string]any{"task": tr.Task, "status": tr.Status, "message": strings.TrimSpace(tr.Message)})
	case "WARN":
		l.Warn("task result", map[string]any{"task": tr.Task, "status": tr.Status, "message": strings.TrimSpace(tr.Message)})
	default:
		l.Error("task result", map[string]any{"task": tr.Task, "status": tr.Status, "message": strings.TrimSpace(tr.Message)})
	}
	return tr
}

// ---------------- CSV writers -----------------------

func finishCSV(writer *csv.Writer, output io.Closer, writeErr error) error {
	writer.Flush()
	if writeErr == nil {
		writeErr = writer.Error()
	}
	return errors.Join(writeErr, output.Close())
}

func markdownCell(value any) string {
	if value == nil {
		return ""
	}
	return strings.NewReplacer(
		"&", "&amp;", "<", "&lt;", ">", "&gt;", "|", "&#124;",
		"\\", "&#92;", "`", "&#96;", "*", "&#42;", "_", "&#95;", "[", "&#91;", "]", "&#93;",
		"\r\n", "<br>", "\n", "<br>", "\r", "<br>",
	).Replace(scrubURIs(fmt.Sprint(value)))
}

func renderSummaryMarkdown(writer io.Writer, results []TaskResult) error {
	return renderMarkdownReport(writer, results, appName+" Report")
}

func renderMarkdownReport(writer io.Writer, results []TaskResult, title string) error {
	var document strings.Builder
	row := func(cells ...any) {
		document.WriteString("|")
		for _, cell := range cells {
			document.WriteString(" " + markdownCell(cell) + " |")
		}
		document.WriteString("\n")
	}
	document.WriteString("# " + markdownCell(title) + "\n\n")
	if len(results) == 0 {
		document.WriteString("No applicable checks completed; readiness could not be determined.\n\n")
	}
	document.WriteString("## Overview\n\n")
	row("Check", "Result", "Findings")
	row("---", "---", "---")
	for _, result := range results {
		row(strings.ReplaceAll(result.Task, "_", " "), result.Status, result.Message)
	}
	for _, result := range results {
		findings, _ := dig(result.Data, "quickSummary").([]any)
		switch result.Task {
		case "chunk_distribution_compare":
			document.WriteString("\n## Shard Balance\n\n")
			for _, field := range []string{"balanceNarrative", "guidance"} {
				if value, ok := dig(result.Data, field).(string); ok && value != "" {
					document.WriteString(markdownCell(value) + "\n\n")
				}
			}
			if len(findings) == 0 {
				document.WriteString(markdownCell(result.Message) + "\n")
				continue
			}
			row("Namespace", "Result", "Destination Distribution", "Equal-Share Target Per Shard", "Difference", "Context")
			row("---", "---", "---", "---", "---", "---")
			for _, finding := range findings {
				record, _ := finding.(map[string]any)
				distribution := []string{}
				shards, _ := record["shards"].([]any)
				for _, entry := range shards {
					shard, _ := entry.(map[string]any)
					distribution = append(distribution, fmt.Sprintf("%v: %v (%v%% of total)", shard["shard"], shard["amount"], shard["sharePercent"]))
				}
				row(record["ns"], record["assessment"], strings.Join(distribution, "\n"), record["targetPerShard"], record["explain"], record["context"])
			}
		case "index_count_compare":
			findings = indexDetailsRows(result.Data)
			if len(findings) == 0 {
				continue
			}
			document.WriteString("\n## Index Differences\n\nExpected differences remain visible; they do not count as missing or unexpected extra indexes. Recheck with --strict after commit.\n\n")
			expectedByNamespace := map[string][]string{}
			expected, _ := dig(result.Data, "expectedDifferences").([]any)
			for _, entry := range expected {
				record, _ := entry.(map[string]any)
				namespace, _ := record["namespace"].(string)
				changes := []string{}
				if record["kind"] != "temporaryIndex" {
					differences, _ := record["differences"].([]any)
					for _, difference := range differences {
						option, _ := difference.(map[string]any)
						changes = append(changes, fmt.Sprintf("%v: %v -> %v", option["option"], option["source"], option["destination"]))
					}
				}
				reason, _ := record["reason"].(string)
				expectedByNamespace[namespace] = append(expectedByNamespace[namespace], fmt.Sprintf("%v: %s%s", record["destinationIndex"], strings.Join(changes, "; ")+" ", reason))
			}
			row("Namespace", "Result", "Source / Destination Index Counts", "Missing on Destination", "Unexpected Extras", "Expected During Migration")
			row("---", "---", "---", "---", "---", "---")
			for _, finding := range findings {
				record, _ := finding.(map[string]any)
				namespace, _ := record["ns"].(string)
				indexList := func(countKey, sampleKey, moreKey string) string {
					names := []string{}
					entries, _ := record[sampleKey].([]any)
					for _, name := range entries {
						names = append(names, fmt.Sprint(name))
					}
					text := itoaInt(record[countKey])
					if len(names) > 0 {
						text += ": " + strings.Join(names, ", ")
					}
					if more := toInt(record[moreKey]); more > 0 {
						text += fmt.Sprintf(" (+%d more)", more)
					}
					return text
				}
				notes := strings.Join(expectedByNamespace[namespace], "\n")
				if notes == "" {
					parts := []string{}
					for _, key := range []string{"expectedIndexNames", "expectedReasons"} {
						entries, _ := record[key].([]any)
						for _, entry := range entries {
							parts = append(parts, fmt.Sprint(entry))
						}
					}
					notes = strings.Join(parts, "\n")
				}
				if count := toInt(record["expectedDifferenceCount"]); count > 0 {
					notes = fmt.Sprintf("%d expected difference(s)\n%s", count, notes)
				}
				if strings.HasPrefix(namespace, "__mdb_internal_atlas.") {
					notes = "Atlas service metadata, not a temporary mongosync index. It is not removed during commit."
				}
				row(namespace, record["assessment"], fmt.Sprintf("%s / %s", itoaInt(record["sourceCount"]), itoaInt(record["destinationCount"])), indexList("missingCount", "missingSample", "moreMissing"), indexList("extraCount", "extraSample", "moreExtra"), notes)
			}
		}
	}
	document.WriteString("\nThis report does not authorize application cutover. Confirm migration completion and verification before directing traffic to the destination.\n")
	written, err := io.WriteString(writer, document.String())
	if err == nil && written != document.Len() {
		err = io.ErrShortWrite
	}
	return err
}

func writeSummaryMarkdown(path string, results []TaskResult) (err error) {
	output, err := openPrivateFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, output.Close()) }()
	return renderSummaryMarkdown(output, results)
}

func writeSummaryCSV(path string, results []TaskResult) (err error) {
	f, err := openPrivateFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC)
	if err != nil {
		return err
	}
	w := csv.NewWriter(f)
	defer func() { err = finishCSV(w, f, err) }()
	if err := w.Write([]string{"task", "status", "message"}); err != nil {
		return err
	}
	for _, r := range results {
		if err := w.Write([]string{r.Task, r.Status, strings.ReplaceAll(strings.TrimSpace(r.Message), "\n", " ")}); err != nil {
			return err
		}
	}
	return nil
}

func maybeWriteIndexDetailsMarkdown(path string, results []TaskResult) (bool, error) {
	var idx *TaskResult
	for i := range results {
		if results[i].Task == "index_count_compare" {
			idx = &results[i]
			break
		}
	}
	if idx == nil {
		return false, nil
	}
	totalMissing := toInt(dig(idx.Data, "summary", "totalMissingIndexes"))
	totalExtra := toInt(dig(idx.Data, "summary", "totalExtraIndexesOnDestination"))
	totalExpected := toInt(dig(idx.Data, "summary", "expectedMongosyncDifferences"))
	if totalExpected == 0 && (strings.ToUpper(idx.Status) == "OK" || (totalMissing == 0 && totalExtra == 0)) {
		return false, nil
	}
	if len(indexDetailsRows(idx.Data)) > 0 {
		return true, writeIndexDetailsMarkdown(path, *idx)
	}
	return false, nil
}

func indexDetailsRows(data any) []any {
	perNs, _ := dig(data, "perNamespace").(map[string]any)
	if len(perNs) == 0 {
		quick, _ := dig(data, "quickSummary").([]any)
		return quick
	}
	keys := make([]string, 0, len(perNs))
	for namespace := range perNs {
		keys = append(keys, namespace)
	}
	sort.Strings(keys)
	rows := make([]any, 0, len(keys))
	for _, namespace := range keys {
		record, _ := perNs[namespace].(map[string]any)
		row := map[string]any{"ns": namespace}
		for key, value := range record {
			row[key] = value
		}
		missing, _ := record["missingOnDestination"].([]any)
		extra, _ := record["extraOnDestination"].([]any)
		row["missingCount"], row["missingSample"], row["moreMissing"] = len(missing), missing, 0
		row["extraCount"], row["extraSample"], row["moreExtra"] = len(extra), extra, 0
		rows = append(rows, row)
	}
	return rows
}

func writeIndexDetailsMarkdown(path string, result TaskResult) (err error) {
	output, err := openPrivateFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, output.Close()) }()
	return renderMarkdownReport(output, []TaskResult{result}, "Index Details")
}

// --------------- Verdict + filtering ----------------

func filterOutSkip(results []TaskResult) []TaskResult {
	out := make([]TaskResult, 0, len(results))
	for _, r := range results {
		if strings.ToUpper(r.Status) == "SKIP" {
			continue
		}
		out = append(out, r)
	}
	return out
}

func resultsExitCode(results []TaskResult) int {
	if len(results) == 0 {
		return 3
	}
	exitCode := 0
	for _, result := range results {
		switch strings.ToUpper(result.Status) {
		case "OK":
		case "WARN":
			exitCode = 3
		default:
			return 1
		}
	}
	return exitCode
}

func printTerminalSummary(writer io.Writer, results []TaskResult, jsonPath, csvPath, summaryPath string, hasIndexDetails bool) {
	total := len(results)
	var warnCnt, errCnt int
	var notOK []TaskResult
	for _, r := range results {
		switch strings.ToUpper(r.Status) {
		case "OK":
		case "WARN":
			warnCnt++
			notOK = append(notOK, r)
		case "ERROR":
			errCnt++
			notOK = append(notOK, r)
		default:
			warnCnt++
			notOK = append(notOK, r)
		}
	}
	jsonHint := firstNonEmpty(jsonPath, appName+"_report.json")
	indexPath := filepath.Join(filepath.Dir(jsonHint), "index_details.md")
	csvHint := csvPath
	if strings.TrimSpace(csvHint) == "" {
		csvHint = "(not requested)"
	}

	if warnCnt == 0 && errCnt == 0 {
		if total == 0 {
			fmt.Fprintln(writer, "\n No applicable checks completed; readiness could not be determined.")
		} else {
			fmt.Fprintf(writer, "\n All %d applicable checks passed. Confirm migration completion before cutover.\n", total)
		}
		fmt.Fprintf(writer, "   JSON: %s\n", jsonHint)
		if summaryPath != "" {
			fmt.Fprintf(writer, "   Markdown: %s\n", summaryPath)
		}
		if csvPath != "" {
			fmt.Fprintf(writer, "   CSV : %s\n", csvHint)
		}
		if hasIndexDetails {
			fmt.Fprintf(writer, "   Index MD: %s\n", indexPath)
		}
		return
	}
	fmt.Fprintf(writer, "\n Attention: %d of %d checks need review (%d WARN, %d ERROR):\n", warnCnt+errCnt, total, warnCnt, errCnt)
	for _, r := range notOK {
		fmt.Fprintf(writer, "   - %s — %s: %s\n", r.Task, strings.ToUpper(r.Status), strings.TrimSpace(r.Message))
	}
	fmt.Fprintf(writer, "\nSee details:\n   JSON report : %s\n", jsonHint)
	if summaryPath != "" {
		fmt.Fprintf(writer, "   Summary MD  : %s\n", summaryPath)
	}
	if csvPath != "" {
		fmt.Fprintf(writer, "   Summary CSV : %s\n", csvHint)
	}
	if hasIndexDetails {
		fmt.Fprintf(writer, "   Index MD    : %s\n", indexPath)
	}
}

// ------------------------------ main ----------------

func main() {
	os.Exit(run())
}

func run() int {
	sourceURIFile := flag.String("source-uri-file", "", "Read the source MongoDB URI from an owner-only file (or use "+sourceURIEnv+")")
	destURIFile := flag.String("dest-uri-file", "", "Read the destination MongoDB URI from an owner-only file (or use "+destURIEnv+")")
	mongoshPathFlag := flag.String("mongosh-path", "mongosh", "Path or PATH name of the mongosh executable")
	outFile := flag.String("out", appName+"_report.json", "Write aggregate JSON to this file and place all other output files in its directory (defaults to the current working directory)")
	warnThreshold := flag.Float64("warn-threshold", 0.25, "Warn threshold as a fraction in (0,1) (task-specific)")
	strict := flag.Bool("strict", false, "Disable pre-cutover index allowances and require exact index attributes; use after cutover")
	noProgress := flag.Bool("no-progress", false, "Disable live task progress on stderr")
	summaryOut := flag.String("summary-out", "", "Write Markdown details using this filename in the --out directory; any supplied directory is ignored")
	csvOut := flag.String("csv-out", "", "Write the legacy summary CSV using this filename in the --out directory; any supplied directory is ignored")
	execTimeout := flag.Duration("exec-timeout", 5*time.Minute, "Per-script execution timeout (e.g. 30s, 2m, 10m). 0 disables the timeout. When unset, per-script defaults apply for known catalog-heavy checks.")
	flag.Parse()
	if flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "ERROR unexpected positional arguments; use --help for usage")
		return 2
	}

	*outFile = filepath.Clean(firstNonEmpty(*outFile, appName+"_report.json"))
	outputDir := filepath.Dir(*outFile)
	for _, outputFile := range []*string{summaryOut, csvOut} {
		if *outputFile != "" {
			*outputFile = filepath.Join(outputDir, filepath.Base(*outputFile))
		}
	}
	indexPath := filepath.Join(outputDir, "index_details.md")
	logPath := filepath.Join(outputDir, appName+".log")
	outputPaths := make(map[string]bool)
	for _, outputPath := range []string{*outFile, *summaryOut, *csvOut, indexPath, logPath} {
		if outputPath == "" {
			continue
		}
		key := strings.ToLower(outputPath)
		if outputPaths[key] {
			fmt.Fprintf(os.Stderr, "ERROR output filenames must be distinct (ignoring case): %s\n", outputPath)
			return 2
		}
		outputPaths[key] = true
	}

	indexMode := "mongosync-precommit"
	if *strict {
		indexMode = "strict"
	}

	sourceURI, sourceURIMethod, err := resolveURI(*sourceURIFile, sourceURIEnv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR resolving source URI: %v\n", err)
		return 2
	}
	destURI, destURIMethod, err := resolveURI(*destURIFile, destURIEnv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR resolving destination URI: %v\n", err)
		return 2
	}
	if destURI == "" {
		fmt.Fprintf(os.Stderr, "ERROR destination URI is required; use --dest-uri-file or %s\n", destURIEnv)
		return 2
	}

	// Detect whether the user passed --exec-timeout explicitly. If yes, the flag
	// value overrides per-script defaults; if not, known long-running scripts
	// pick up their tuned defaults from perScriptTimeout.
	execTimeoutExplicit := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "exec-timeout" {
			execTimeoutExplicit = true
		}
	})

	if math.IsNaN(*warnThreshold) || *warnThreshold <= 0 || *warnThreshold >= 1 {
		fmt.Fprintf(os.Stderr, "ERROR --warn-threshold must be in (0,1); got %v\n", *warnThreshold)
		return 2
	}
	if *execTimeout < 0 {
		fmt.Fprintf(os.Stderr, "ERROR --exec-timeout must be >= 0 (0 disables the timeout); got %v\n", *execTimeout)
		return 2
	}

	logger, err := newTextLogger(logPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR creating logger: %v\n", err)
		return 1
	}
	defer logger.Close()

	fmt.Fprintf(os.Stderr, "Logging to %s\n", logger.Path)
	logger.Info("starting "+appName, map[string]any{
		"version": appVersion, "taskSource": "embedded", "warnThreshold": *warnThreshold, "indexMode": indexMode,
		"jsonOut": firstNonEmpty(*outFile, "(stdout)"), "csvOut": firstNonEmpty(*csvOut, "(none)"), "summaryOut": firstNonEmpty(*summaryOut, "(none)"), "logFile": logger.Path,
	})
	logger.Debug("uri inputs", map[string]any{"source": sourceURIMethod, "destination": destURIMethod})

	mongoshPath, err := resolveMongoshPath(*mongoshPathFlag)
	if err != nil {
		logger.Error("mongosh lookup failed", map[string]any{"requested": *mongoshPathFlag, "error": err.Error()})
		fmt.Fprintf(os.Stderr, "mongosh executable not found: %v\n", err)
		return 1
	}

	tasks, err := readEmbeddedTasks()
	if err != nil {
		logger.Error("embedded task loading failed", map[string]any{"error": err.Error()})
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	logger.Debug("loaded embedded scripts", map[string]any{"count": len(tasks)})

	interactiveProgress := term.IsTerminal(int(os.Stderr.Fd())) && os.Getenv("TERM") != "dumb"
	if width, _, err := term.GetSize(int(os.Stderr.Fd())); err == nil && width < 70 {
		interactiveProgress = false
	}
	var results []TaskResult
	for taskIndex, task := range tasks {
		t := *execTimeout
		if !execTimeoutExplicit {
			if override, ok := perScriptTimeout[filepath.Base(task.path)]; ok {
				t = override
			}
		}
		run := func() TaskResult {
			return runScriptBody(logger, mongoshPath, task.path, sourceURI, destURI, *warnThreshold, t, task.body, indexMode)
		}
		var tr TaskResult
		if *noProgress {
			tr = run()
		} else {
			tr = runTaskWithProgress(os.Stderr, interactiveProgress, taskIndex, len(tasks), task.path, run)
		}
		tr.ScriptFile = task.path
		results = append(results, tr)
	}

	// Drop SKIP tasks everywhere
	results = filterOutSkip(results)

	report := JSONReport{MigrationCutoverReadinessCheckVersion: appVersion, Results: results}

	if err := writeJSON(*outFile, report); err != nil {
		logger.Error("write json failed", map[string]any{"path": firstNonEmpty(*outFile, "(stdout)"), "error": err.Error()})
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	logger.Info("wrote json", map[string]any{"path": firstNonEmpty(*outFile, "(stdout)")})

	if *summaryOut != "" {
		if err := writeSummaryMarkdown(*summaryOut, results); err != nil {
			logger.Error("write summary markdown failed", map[string]any{"path": *summaryOut, "error": err.Error()})
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		logger.Info("wrote summary markdown", map[string]any{"path": *summaryOut})
	}

	if *csvOut != "" {
		if err := writeSummaryCSV(*csvOut, results); err != nil {
			logger.Error("write summary csv failed", map[string]any{"path": *csvOut, "error": err.Error()})
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		logger.Info("wrote summary csv", map[string]any{"path": *csvOut})
	}

	wroteIndex := false
	if wrote, err := maybeWriteIndexDetailsMarkdown(indexPath, results); err != nil {
		logger.Error("write index details markdown failed", map[string]any{"error": err.Error()})
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	} else if wrote {
		wroteIndex = true
		logger.Info("wrote index details markdown", map[string]any{"path": indexPath})
	}

	printTerminalSummary(os.Stderr, results, *outFile, *csvOut, *summaryOut, wroteIndex)
	logger.Info("printed terminal verdict", nil)
	logger.Info("done", nil)
	return resultsExitCode(results)
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
