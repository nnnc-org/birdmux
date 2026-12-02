// Package plan describes system changes as a list of steps that can be
// printed (--dry-run) or executed. Steps are plain commands and file
// writes, so what `--dry-run` prints is exactly what a real run does.
package plan

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strings"
)

// Step is one change.
type Step struct {
	// Desc says what the step is for.
	Desc string

	// Exactly one of Argv, File or Mkdir is set.
	Argv  []string
	Stdin string
	File  *File
	Mkdir *Dir

	// Unless is a probe command; if it succeeds the step is already done
	// and is skipped.
	Unless []string
	// OnlyIf is a probe command; if it fails the step does not apply and
	// is skipped.
	OnlyIf []string
	// IgnoreError lets the plan continue if the step fails (used by
	// teardown, which must get as far as it can).
	IgnoreError bool
}

// File is a file to write.
type File struct {
	Path    string
	Mode    fs.FileMode
	Content string
}

// Dir is a directory to create (with parents).
type Dir struct {
	Path string
	Mode fs.FileMode
}

// Sh wraps a shell snippet as an argv, for probes that need pipes.
func Sh(script string) []string { return []string{"sh", "-c", script} }

// Render prints a step as shell-like text.
func (s Step) Render() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n", s.Desc)
	var cmd string
	switch {
	case s.File != nil:
		fmt.Fprintf(&b, "install -m %04o /dev/stdin %s <<'EOF'\n%sEOF\n", s.File.Mode.Perm(), shellQuote(s.File.Path), ensureNL(s.File.Content))
		return wrapProbes(b.String(), s)
	case s.Mkdir != nil:
		cmd = fmt.Sprintf("install -d -m %04o %s", s.Mkdir.Mode.Perm(), shellQuote(s.Mkdir.Path))
	default:
		cmd = joinArgv(s.Argv)
		if s.Stdin != "" {
			cmd += " <<'EOF'\n" + ensureNL(s.Stdin) + "EOF"
		}
	}
	if s.IgnoreError {
		cmd += " || true"
	}
	b.WriteString(cmd + "\n")
	return wrapProbes(b.String(), s)
}

func wrapProbes(text string, s Step) string {
	var prefix []string
	if len(s.OnlyIf) > 0 {
		prefix = append(prefix, "# only if: "+joinArgv(s.OnlyIf))
	}
	if len(s.Unless) > 0 {
		prefix = append(prefix, "# skip if: "+joinArgv(s.Unless))
	}
	if len(prefix) == 0 {
		return text
	}
	// Put the probe comments right after the description line.
	desc, rest, _ := strings.Cut(text, "\n")
	return desc + "\n" + strings.Join(prefix, "\n") + "\n" + rest
}

func ensureNL(s string) string {
	if s == "" || strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}

func joinArgv(argv []string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = shellQuote(a)
	}
	return strings.Join(q, " ")
}

func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./:=,+@%", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Runner executes or prints steps.
type Runner struct {
	DryRun bool
	Out    io.Writer
	// Verbose also prints skipped steps and command output.
	Verbose bool
}

// Run runs the steps in order and stops at the first failure that is not
// ignorable.
func (r *Runner) Run(ctx context.Context, steps []Step) error {
	if r.DryRun {
		for i, s := range steps {
			if i > 0 {
				fmt.Fprintln(r.Out)
			}
			fmt.Fprint(r.Out, s.Render())
		}
		return nil
	}
	for _, s := range steps {
		if len(s.OnlyIf) > 0 && !probe(ctx, s.OnlyIf) {
			r.note("skip (does not apply)", s)
			continue
		}
		if len(s.Unless) > 0 && probe(ctx, s.Unless) {
			r.note("skip (already done)", s)
			continue
		}
		fmt.Fprintf(r.Out, "• %s\n", s.Desc)
		if err := r.exec(ctx, s); err != nil {
			if s.IgnoreError {
				fmt.Fprintf(r.Out, "  (ignored) %v\n", err)
				continue
			}
			return fmt.Errorf("%s: %w", s.Desc, err)
		}
	}
	return nil
}

func (r *Runner) note(why string, s Step) {
	if r.Verbose {
		fmt.Fprintf(r.Out, "· %s: %s\n", s.Desc, why)
	}
}

func (r *Runner) exec(ctx context.Context, s Step) error {
	switch {
	case s.File != nil:
		return writeFile(s.File)
	case s.Mkdir != nil:
		if err := os.MkdirAll(s.Mkdir.Path, s.Mkdir.Mode); err != nil {
			return err
		}
		return os.Chmod(s.Mkdir.Path, s.Mkdir.Mode)
	}
	cmd := exec.CommandContext(ctx, s.Argv[0], s.Argv[1:]...)
	if s.Stdin != "" {
		cmd.Stdin = strings.NewReader(s.Stdin)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if r.Verbose && out.Len() > 0 {
		fmt.Fprintf(r.Out, "  %s\n", strings.ReplaceAll(strings.TrimSpace(out.String()), "\n", "\n  "))
	}
	if err != nil {
		msg := strings.TrimSpace(out.String())
		if msg == "" {
			return fmt.Errorf("%s: %w", joinArgv(s.Argv), err)
		}
		return fmt.Errorf("%s: %w: %s", joinArgv(s.Argv), err, msg)
	}
	return nil
}

func probe(ctx context.Context, argv []string) bool {
	return exec.CommandContext(ctx, argv[0], argv[1:]...).Run() == nil
}

func writeFile(f *File) error {
	tmp := f.Path + ".birdmux-tmp"
	if err := os.WriteFile(tmp, []byte(ensureNL(f.Content)), f.Mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, f.Mode); err != nil {
		return err
	}
	return os.Rename(tmp, f.Path)
}

// QuoteArg quotes one word for a POSIX shell, only when needed.
func QuoteArg(s string) string { return shellQuote(s) }

// QuoteArgs renders argv as a shell command line.
func QuoteArgs(argv []string) string { return joinArgv(argv) }
