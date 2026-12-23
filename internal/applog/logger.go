package applog

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultMaxBytes is the size threshold (5 MB) at which error.log rotates to error.log.1.
	DefaultMaxBytes int64 = 5 * 1024 * 1024
	logFileName           = "error.log"
	logFilePerm           = 0o600
)

var (
	urlUserinfoRe   = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*)://[^/\s?#@]+@`)
	bearerSecretRe  = regexp.MustCompile(`(?i)\b(Bearer|Token)\s+[^\s"',;}\]]+`)
	jsonSecretRe    = regexp.MustCompile(`(?i)"([^"]*(?:token|secret|password|passwd)[^"]*)"\s*:\s*"(?:\\.|[^"\\])*"`)
	kvSecretRe      = regexp.MustCompile(`(?i)\b([a-z0-9_.-]*(?:token|secret|password|passwd)[a-z0-9_.-]*)\s*=\s*("[^"]*"|'[^']*'|[^\s&"',;}\]]+)`)
	persistKeywords = []string{"warn", "error", "fatal", "panic", "failed"}
)

// Sanitize redacts Bearer tokens, URL userinfo credentials, and token/secret/password
// key-value or JSON fields from log lines before they reach stderr or disk.
func Sanitize(s string) string {
	if s == "" {
		return ""
	}
	out := urlUserinfoRe.ReplaceAllString(s, "${1}://[REDACTED]@")
	out = bearerSecretRe.ReplaceAllString(out, "${1} [REDACTED]")
	out = jsonSecretRe.ReplaceAllString(out, `"${1}":"[REDACTED]"`)
	out = kvSecretRe.ReplaceAllString(out, "${1}=[REDACTED]")
	return out
}

func shouldPersistLine(line string) bool {
	lower := strings.ToLower(line)
	for _, kw := range persistKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// Logger writes sanitized application logs to stderr and lazily persists warnings,
// errors, fatals, and panics to <data_dir>/error.log (mode 0600) with size rotation.
type Logger struct {
	dataDir  string
	path     string
	maxBytes int64
	stderr   io.Writer

	mu     sync.Mutex
	file   *os.File
	size   int64
	closed bool
}

// Init creates a persistent error logger targeting <dataDir>/error.log.
// The log file is created lazily on the first persisted warning/error/fatal/panic entry.
func Init(dataDir string) (*Logger, error) {
	trimmed := strings.TrimSpace(dataDir)
	if trimmed == "" {
		return nil, fmt.Errorf("applog: dataDir is required")
	}
	cleanDir := filepath.Clean(trimmed)
	return &Logger{
		dataDir:  cleanDir,
		path:     filepath.Join(cleanDir, logFileName),
		maxBytes: DefaultMaxBytes,
		stderr:   os.Stderr,
	}, nil
}

// Path returns the full path of the error log file (<data_dir>/error.log).
func (l *Logger) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Close flushes and closes the underlying error.log file handle if it was opened.
func (l *Logger) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	l.size = 0
	return err
}

// StdLogWriter returns an io.Writer suitable for log.SetOutput.
// All lines are sanitized and written to stderr; lines containing warn/error/fatal/panic/failed
// (case-insensitively) are also persisted to <data_dir>/error.log.
func (l *Logger) StdLogWriter() io.Writer {
	return &stdLogWriter{logger: l}
}

type stdLogWriter struct {
	logger *Logger
}

func (w *stdLogWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	sanitized := Sanitize(string(p))
	if w.logger == nil {
		_, _ = io.WriteString(os.Stderr, sanitized)
		return len(p), nil
	}

	w.logger.mu.Lock()
	defer w.logger.mu.Unlock()

	if w.logger.stderr != nil {
		_, _ = io.WriteString(w.logger.stderr, sanitized)
	}

	// If line 1 matches a persisted level/keyword (e.g. log.Printf("[ERROR] ...\n%s", stack)),
	// keep the entire multi-line record intact so panic stack traces are never stripped.
	// Otherwise filter line-by-line for mixed writes that begin with informational lines.
	firstLine := sanitized
	if idx := strings.IndexByte(sanitized, '\n'); idx >= 0 {
		firstLine = sanitized[:idx+1]
	}
	var persist strings.Builder
	if shouldPersistLine(firstLine) {
		persist.WriteString(sanitized)
		if !strings.HasSuffix(sanitized, "\n") {
			persist.WriteByte('\n')
		}
	} else {
		remaining := sanitized
		for len(remaining) > 0 {
			var line string
			if idx := strings.IndexByte(remaining, '\n'); idx >= 0 {
				line = remaining[:idx+1]
				remaining = remaining[idx+1:]
			} else {
				line = remaining
				remaining = ""
			}
			if shouldPersistLine(line) {
				persist.WriteString(line)
				if !strings.HasSuffix(line, "\n") {
					persist.WriteByte('\n')
				}
			}
		}
	}
	if persist.Len() > 0 {
		_ = w.logger.writeFileLocked([]byte(persist.String()), false)
	}
	return len(p), nil
}

// Warn writes a sanitized warning line to both stderr and <data_dir>/error.log.
func (l *Logger) Warn(format string, args ...any) {
	l.writeLevel("WARN", fmt.Sprintf(format, args...), false)
}

// Error writes a sanitized error line to both stderr and <data_dir>/error.log.
func (l *Logger) Error(format string, args ...any) {
	l.writeLevel("ERROR", fmt.Sprintf(format, args...), false)
}

// LogPanic writes a sanitized panic record and stack trace to both stderr and <data_dir>/error.log,
// syncing the file to disk before returning.
func (l *Logger) LogPanic(r any, stack []byte) {
	var b strings.Builder
	fmt.Fprintf(&b, "%v", r)
	if len(stack) > 0 {
		b.WriteByte('\n')
		b.Write(stack)
	}
	l.writeLevel("PANIC", b.String(), true)
}

func (l *Logger) writeLevel(level, body string, syncFile bool) {
	ts := time.Now().UTC().Format(time.RFC3339)
	msg := Sanitize(strings.TrimRight(body, "\r\n"))
	line := fmt.Sprintf("%s [%s] %s\n", ts, level, msg)

	if l == nil {
		_, _ = io.WriteString(os.Stderr, line)
		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.stderr != nil {
		_, _ = io.WriteString(l.stderr, line)
	}
	_ = l.writeFileLocked([]byte(line), syncFile)
}

func (l *Logger) writeFileLocked(data []byte, syncFile bool) error {
	if l.closed || len(data) == 0 {
		return nil
	}
	if err := l.ensureOpenLocked(); err != nil {
		return err
	}
	if l.maxBytes > 0 && (l.size > l.maxBytes || (l.size > 0 && l.size+int64(len(data)) > l.maxBytes)) {
		if err := l.rotateLocked(); err != nil {
			return err
		}
	}
	n, err := l.file.Write(data)
	l.size += int64(n)
	if err != nil {
		return err
	}
	if syncFile {
		_ = l.file.Sync()
	}
	return nil
}

func (l *Logger) ensureOpenLocked() error {
	if l.file != nil {
		return nil
	}
	if err := os.MkdirAll(l.dataDir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, logFilePerm)
	if err != nil {
		return err
	}
	_ = f.Chmod(logFilePerm)
	var size int64
	if info, statErr := f.Stat(); statErr == nil {
		size = info.Size()
	}
	l.file = f
	l.size = size
	return nil
}

func (l *Logger) rotateLocked() error {
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
	backupPath := l.path + ".1"
	if err := os.Rename(l.path, backupPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, logFilePerm)
	if err != nil {
		return err
	}
	_ = f.Chmod(logFilePerm)
	l.file = f
	l.size = 0
	return nil
}
