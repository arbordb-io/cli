// Package envfile reads and writes the settings file a project connects with.
package envfile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// The settings' names.
const (
	Addr      = "ARBOR_ADDR"
	APIKey    = "ARBOR_API_KEY"
	Namespace = "ARBOR_NAMESPACE"
)

// ErrTracked means git would store the file, so no key may be written to it.
var ErrTracked = errors.New("git would track this file")

var (
	line  = regexp.MustCompile(`^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*?)\s*$`)
	plain = regexp.MustCompile(`^[A-Za-z0-9_.:/@+=-]*$`)
)

// Read returns the file's settings; a missing file has none.
func Read(path string) (map[string]string, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for l := range strings.Lines(string(raw)) {
		if m := line.FindStringSubmatch(strings.TrimRight(l, "\r\n")); m != nil {
			out[m[1]] = unquote(m[2])
		}
	}
	return out, nil
}

func unquote(v string) string {
	if len(v) >= 2 && (v[0] == '\'' || v[0] == '"') {
		if end := strings.IndexByte(v[1:], v[0]); end >= 0 {
			return v[1 : end+1]
		}
	}
	if i := strings.Index(v, " #"); i >= 0 {
		v = strings.TrimSpace(v[:i])
	}
	return v
}

func quote(v string) (string, error) {
	switch {
	case plain.MatchString(v):
		return v, nil
	case strings.ContainsAny(v, "'\r\n\x00"):
		return "", fmt.Errorf("%q can't be written to a settings file", v)
	}
	return "'" + v + "'", nil
}

// Setting is one name and value to write.
type Setting struct{ Name, Value string }

// Write puts settings in the file, replacing those already there and keeping every other
// line. Only the person can read the result. Call CheckSafe first.
func Write(path string, settings []Setting) (err error) {
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	replaced := map[string]bool{}
	for _, s := range settings {
		replaced[s.Name] = true
	}
	var out bytes.Buffer
	for l := range strings.Lines(string(raw)) {
		l = strings.TrimRight(l, "\r\n")
		if m := line.FindStringSubmatch(l); m != nil && replaced[m[1]] {
			continue
		}
		out.WriteString(l + "\n")
	}
	for _, s := range settings {
		v, err := quote(s.Value)
		if err != nil {
			return err
		}
		out.WriteString(s.Name + "=" + v + "\n")
	}

	// CreateTemp makes the file 0600, and the rename leaves either the old file or the new.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".arbordb-*.local")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if _, err = tmp.Write(out.Bytes()); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// CheckSafe reports whether a key may be written to path: it must be an ordinary file, or
// not exist yet, that git ignores. Outside a git repository any path is fine.
func CheckSafe(ctx context.Context, path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return err
	}
	info, err := os.Lstat(abs)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not an ordinary file", path)
	}
	if !inRepository(dir) {
		return nil
	}
	name := filepath.Base(abs)
	// Ignored files that were added anyway are still tracked, so ask both.
	switch code, err := git(ctx, dir, "ls-files", "--error-unmatch", "--", name); {
	case err != nil:
		return err
	case code == 0:
		return ErrTracked
	}
	switch code, err := git(ctx, dir, "check-ignore", "-q", "--", name); {
	case err != nil:
		return err
	case code == 0:
		return nil
	case code == 1:
		return ErrTracked
	default:
		return errors.New("git could not say whether it would track the file")
	}
}

func inRepository(dir string) bool {
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

// git runs a read-only git command in dir, with the one setting that could start another
// program turned off, and returns its exit code.
func git(ctx context.Context, dir string, args ...string) (int, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.fsmonitor=false"}, args...)...)
	cmd.Dir = dir
	err := cmd.Run()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	if err != nil {
		return 0, fmt.Errorf("git is needed to check that the file stays private: %w", err)
	}
	return 0, nil
}
