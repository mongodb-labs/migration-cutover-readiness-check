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

const appVersion = "0.8.0"

const (
	sourceURIEnv = "PRECUTOVER_SOURCE_URI"
	destURIEnv   = "PRECUTOVER_DEST_URI"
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
	PreCutoverVersion string       `json:"preCutoverVersion"`
	Results           []TaskResult `json:"results"`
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

func newTextLogger() (*TextLogger, error) {
	path := "precutover.log"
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
			tr.Raw = payload
			dec := json.NewDecoder(strings.NewReader(payload))
			dec.UseNumber()
			if err := dec.Decode(&tr); err != nil {
				msg := "Failed to parse script JSON output: " + err.Error()
				if stderrTail != "" {
					msg += " stderr: " + stderrTail
				}
				tr = TaskResult{Task: filepath.Base(scriptPath), Status: "ERROR",
					Message: msg, ScriptFile: filepath.Base(scriptPath), Raw: payload}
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

func maybeWriteIndexDetailsCSV(path string, results []TaskResult) (bool, error) {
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
	if strings.ToUpper(idx.Status) == "OK" || (totalMissing == 0 && totalExtra == 0) {
		return false, nil
	}
	if pn, ok := dig(idx.Data, "perNamespace").(map[string]any); ok && len(pn) > 0 {
		return true, writeIndexDetailsFromPerNamespace(path, pn)
	}
	if qs, ok := dig(idx.Data, "quickSummary").([]any); ok && len(qs) > 0 {
		return true, writeIndexDetailsFromQuickSummary(path, qs)
	}
	return false, nil
}

func writeIndexDetailsFromPerNamespace(path string, perNs map[string]any) (err error) {
	f, err := openPrivateFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC)
	if err != nil {
		return err
	}
	w := csv.NewWriter(f)
	defer func() { err = finishCSV(w, f, err) }()
	if err := w.Write([]string{"namespace", "sourceIndexCount", "destinationIndexCount", "missingOnDestinationCount", "missingOnDestinationSample", "moreMissingOnDestination", "extraOnDestinationCount", "extraOnDestinationSample", "moreExtraOnDestination"}); err != nil {
		return err
	}
	keys := make([]string, 0, len(perNs))
	for k := range perNs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, ns := range keys {
		rec, _ := perNs[ns].(map[string]any)
		missingNames := []string{}
		if arr, ok := rec["missingOnDestination"].([]any); ok {
			for _, v := range arr {
				if s, ok := v.(string); ok {
					missingNames = append(missingNames, s)
				}
			}
		}
		extraNames := []string{}
		if arr, ok := rec["extraOnDestination"].([]any); ok {
			for _, v := range arr {
				if s, ok := v.(string); ok {
					extraNames = append(extraNames, s)
				}
			}
		}
		missingCount := len(missingNames)
		sampleEnd := missingCount
		if sampleEnd > 5 {
			sampleEnd = 5
		}
		missingSample := strings.Join(missingNames[:sampleEnd], " | ")
		more := 0
		if missingCount > sampleEnd {
			more = missingCount - sampleEnd
		}
		extraCount := len(extraNames)
		extraSampleEnd := extraCount
		if extraSampleEnd > 5 {
			extraSampleEnd = 5
		}
		extraSample := strings.Join(extraNames[:extraSampleEnd], " | ")
		moreExtra := 0
		if extraCount > extraSampleEnd {
			moreExtra = extraCount - extraSampleEnd
		}
		if err := w.Write([]string{
			ns,
			itoaInt(rec["sourceCount"]),
			itoaInt(rec["destinationCount"]),
			fmt.Sprintf("%d", missingCount),
			missingSample,
			fmt.Sprintf("%d", more),
			fmt.Sprintf("%d", extraCount),
			extraSample,
			fmt.Sprintf("%d", moreExtra),
		}); err != nil {
			return err
		}
	}
	return nil
}

func writeIndexDetailsFromQuickSummary(path string, quick []any) (err error) {
	f, err := openPrivateFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC)
	if err != nil {
		return err
	}
	w := csv.NewWriter(f)
	defer func() { err = finishCSV(w, f, err) }()
	if err := w.Write([]string{"namespace", "sourceIndexCount", "destinationIndexCount", "missingOnDestinationCount", "missingOnDestinationSample", "moreMissingOnDestination", "extraOnDestinationCount", "extraOnDestinationSample", "moreExtraOnDestination"}); err != nil {
		return err
	}
	for _, row := range quick {
		m, _ := row.(map[string]any)
		ns, _ := m["ns"].(string)
		missingCount := itoaInt(m["missingCount"])
		moreMissing := itoaInt(m["moreMissing"])
		missingSampleVals := []string{}
		if arr, ok := m["missingSample"].([]any); ok {
			for _, x := range arr {
				if s, ok := x.(string); ok {
					missingSampleVals = append(missingSampleVals, s)
				}
			}
		}
		extraCount := itoaInt(m["extraCount"])
		moreExtra := itoaInt(m["moreExtra"])
		extraSampleVals := []string{}
		if arr, ok := m["extraSample"].([]any); ok {
			for _, x := range arr {
				if s, ok := x.(string); ok {
					extraSampleVals = append(extraSampleVals, s)
				}
			}
		}
		missingSample := strings.Join(missingSampleVals, " | ")
		extraSample := strings.Join(extraSampleVals, " | ")
		if err := w.Write([]string{ns, itoaInt(m["sourceCount"]), itoaInt(m["destinationCount"]), missingCount, missingSample, moreMissing, extraCount, extraSample, moreExtra}); err != nil {
			return err
		}
	}
	return nil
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

func printTerminalSummary(writer io.Writer, results []TaskResult, jsonPath, csvPath string, hasIndexDetails bool) {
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
	jsonHint := jsonPath
	if strings.TrimSpace(jsonHint) == "" {
		jsonHint = "(printed to stdout)"
	}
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
		if csvPath != "" {
			fmt.Fprintf(writer, "   CSV : %s\n", csvHint)
		}
		return
	}
	fmt.Fprintf(writer, "\n Attention: %d of %d checks need review (%d WARN, %d ERROR):\n", warnCnt+errCnt, total, warnCnt, errCnt)
	for _, r := range notOK {
		fmt.Fprintf(writer, "   - %s — %s: %s\n", r.Task, strings.ToUpper(r.Status), strings.TrimSpace(r.Message))
	}
	fmt.Fprintf(writer, "\nSee details:\n   JSON report : %s\n", jsonHint)
	if csvPath != "" {
		fmt.Fprintf(writer, "   Summary CSV : %s\n", csvHint)
	}
	if hasIndexDetails {
		fmt.Fprintf(writer, "   Index CSV   : index_details.csv\n")
	}
}

// ------------------------------ main ----------------

func main() {
	os.Exit(run())
}

func run() int {
	sourceURIFile := flag.String("source-uri-file", "", "Read the source MongoDB URI from an owner-only file (or use PRECUTOVER_SOURCE_URI)")
	destURIFile := flag.String("dest-uri-file", "", "Read the destination MongoDB URI from an owner-only file (or use PRECUTOVER_DEST_URI)")
	mongoshPathFlag := flag.String("mongosh-path", "mongosh", "Path or PATH name of the mongosh executable")
	outFile := flag.String("out", "", "Write aggregate JSON to this file (defaults to stdout)")
	warnThreshold := flag.Float64("warn-threshold", 0.25, "Warn threshold as a fraction in (0,1) (task-specific)")
	strict := flag.Bool("strict", false, "Disable pre-cutover index allowances and require exact index attributes; use after cutover")
	noProgress := flag.Bool("no-progress", false, "Disable live task progress on stderr")
	csvOut := flag.String("csv-out", "", "Write a summary CSV to this file (customer-friendly)")
	execTimeout := flag.Duration("exec-timeout", 5*time.Minute, "Per-script execution timeout (e.g. 30s, 2m, 10m). 0 disables the timeout. When unset, per-script defaults apply for known catalog-heavy checks.")
	flag.Parse()
	if flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "ERROR unexpected positional arguments; use --help for usage")
		return 2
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

	logger, err := newTextLogger()
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR creating logger: %v\n", err)
		return 1
	}
	defer logger.Close()

	fmt.Fprintf(os.Stderr, "Logging to %s\n", logger.Path)
	logger.Info("starting precutover", map[string]any{
		"version": appVersion, "taskSource": "embedded", "warnThreshold": *warnThreshold, "indexMode": indexMode,
		"jsonOut": firstNonEmpty(*outFile, "(stdout)"), "csvOut": firstNonEmpty(*csvOut, "(none)"), "logFile": logger.Path,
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

	report := JSONReport{PreCutoverVersion: appVersion, Results: results}

	if err := writeJSON(*outFile, report); err != nil {
		logger.Error("write json failed", map[string]any{"path": firstNonEmpty(*outFile, "(stdout)"), "error": err.Error()})
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	logger.Info("wrote json", map[string]any{"path": firstNonEmpty(*outFile, "(stdout)")})

	if *csvOut != "" {
		if err := writeSummaryCSV(*csvOut, results); err != nil {
			logger.Error("write summary csv failed", map[string]any{"path": *csvOut, "error": err.Error()})
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		logger.Info("wrote summary csv", map[string]any{"path": *csvOut})
	}

	wroteIndex := false
	if wrote, err := maybeWriteIndexDetailsCSV("index_details.csv", results); err != nil {
		logger.Error("write index details csv failed", map[string]any{"error": err.Error()})
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	} else if wrote {
		wroteIndex = true
		logger.Info("wrote index details csv", map[string]any{"path": "index_details.csv"})
	}

	printTerminalSummary(os.Stderr, results, *outFile, *csvOut, wroteIndex)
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
