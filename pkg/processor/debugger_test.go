package processor

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/sonroyaalmerol/go-msbatch/pkg/parser"
)

// debugStubExecutor is a minimal CommandExecutor so debugger tests can drive
// executePipe and redirectManager without importing pkg/executor (cycle).
type debugStubExecutor struct{}

func (debugStubExecutor) ExecCommand(p *Processor, cmd *parser.SimpleCommand) error {
	switch strings.ToLower(cmd.Name) {
	case "echo":
		fmt.Fprintln(p.Stdout, strings.Join(cmd.Words(), " "))
	case "cat":
		if p.Stdin == nil {
			return nil
		}
		_, err := io.Copy(p.Stdout, p.Stdin)
		return err
	case "upper":
		if p.Stdin == nil {
			return nil
		}
		scanner := bufio.NewScanner(p.Stdin)
		for scanner.Scan() {
			fmt.Fprintln(p.Stdout, strings.ToUpper(scanner.Text()))
		}
		return scanner.Err()
	}
	return nil
}

func newDebugProc(t *testing.T, dbg *Debugger) (*Processor, *bytes.Buffer) {
	t.Helper()
	env := NewEmptyEnvironment(true)
	env.Set("X", "1")
	proc := New(env, []string{"test.bat"}, debugStubExecutor{})
	proc.Echo = false
	proc.CurrentFile = "test.bat"
	proc.Console = io.Discard
	var stdout bytes.Buffer
	proc.Stdout = &stdout
	proc.Stderr = io.Discard
	proc.Debugger = dbg
	return proc, &stdout
}

func TestZeroValueDebuggerOutputsToStderr(t *testing.T) {
	if got := (&Debugger{}).out(); got != os.Stderr {
		t.Errorf("(&Debugger{}).out() = %v, want os.Stderr so a zero-value Debugger never writes to a nil writer", got)
	}
}

func TestDebuggerWithoutReaderContinues(t *testing.T) {
	dbg := &Debugger{Enabled: true}
	node := ParseExpanded("rem BREAK\n")[0]
	proc, _ := newDebugProc(t, dbg)
	if got := dbg.CheckAndPrompt(proc, node); got != ActionContinue {
		t.Errorf("CheckAndPrompt() = %v, want ActionContinue because a debugger with no Reader cannot read a command", got)
	}
}

func TestNilDebuggerCheckAndPromptContinues(t *testing.T) {
	node := ParseExpanded("rem BREAK\n")[0]
	proc, _ := newDebugProc(t, nil)
	if got := (*Debugger)(nil).CheckAndPrompt(proc, node); got != ActionContinue {
		t.Errorf("(*Debugger)(nil).CheckAndPrompt() = %v, want ActionContinue", got)
	}
}

// assertDebugIsolation checks debugger output landed in dbgBuf and never in stdout.
func assertDebugIsolation(t *testing.T, stdout, dbgBuf string) {
	t.Helper()
	for _, marker := range []string{"[DEBUG]", "(debug)"} {
		if strings.Contains(stdout, marker) {
			t.Errorf("stdout leaked debugger output %q: %q", marker, stdout)
		}
		if !strings.Contains(dbgBuf, marker) {
			t.Errorf("debugger writer missing %q: %q", marker, dbgBuf)
		}
	}
}

func TestDebuggerOutputIsolatedFromPipeStdout(t *testing.T) {
	tests := []struct {
		name       string
		script     string
		wantStdout string
	}{
		{name: "two_stage", script: "echo hello | cat\n", wantStdout: "hello\n"},
		{name: "three_stage", script: "rem BREAK\necho hello | cat | upper\n", wantStdout: "HELLO\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var dbgBuf bytes.Buffer
			dbg := NewDebugger()
			dbg.Writer = &dbgBuf
			dbg.Reader = bufio.NewReader(strings.NewReader("h\nv\np X\nb 1\nl\nd 1\ns\nc\n"))
			dbg.SetMode(DebugBreakpoints)
			dbg.StepMode = true

			proc, stdout := newDebugProc(t, dbg)
			if err := proc.Execute(ParseExpanded(tt.script)); err != nil {
				t.Fatalf("Execute(%q) error = %v", tt.script, err)
			}

			if got := stdout.String(); got != tt.wantStdout {
				t.Errorf("stdout = %q, want %q", got, tt.wantStdout)
			}
			assertDebugIsolation(t, stdout.String(), dbgBuf.String())
		})
	}
}

func TestDebuggerOutputIsolatedFromRedirects(t *testing.T) {
	t.Chdir(t.TempDir())

	var dbgBuf bytes.Buffer
	dbg := NewDebugger()
	dbg.Writer = &dbgBuf
	dbg.Reader = bufio.NewReader(strings.NewReader("h\nc\n"))
	dbg.SetMode(DebugBreakpoints)
	dbg.StepMode = true

	proc, stdout := newDebugProc(t, dbg)
	script := "echo out > out.txt\necho both > both.txt 2>&1\necho plain\n"
	if err := proc.Execute(ParseExpanded(script)); err != nil {
		t.Fatalf("Execute(%q) error = %v", script, err)
	}

	if !strings.Contains(stdout.String(), "plain") {
		t.Errorf("stdout = %q, want it to contain %q", stdout.String(), "plain")
	}
	assertDebugIsolation(t, stdout.String(), dbgBuf.String())
	for _, tc := range []struct{ file, want string }{
		{"out.txt", "out"},
		{"both.txt", "both"},
	} {
		data, err := os.ReadFile(tc.file)
		if err != nil {
			t.Fatalf("ReadFile(%q) error = %v", tc.file, err)
		}
		content := string(data)
		if !strings.Contains(content, tc.want) {
			t.Errorf("%s = %q, want it to contain %q", tc.file, content, tc.want)
		}
		for _, marker := range []string{"[DEBUG]", "(debug)"} {
			if strings.Contains(content, marker) {
				t.Errorf("%s leaked debugger output %q: %q", tc.file, marker, content)
			}
		}
	}
}

func TestDebuggerConcurrentPipeRace(t *testing.T) {
	var dbgBuf bytes.Buffer
	dbg := NewDebugger()
	dbg.Writer = &dbgBuf
	dbg.Reader = bufio.NewReader(strings.NewReader(strings.Repeat("s\n", 16) + "c\n"))
	dbg.SetMode(DebugBreakpoints)
	dbg.StepMode = true

	proc, stdout := newDebugProc(t, dbg)
	script := strings.Repeat("echo alpha | cat | upper | cat\n", 4)
	if err := proc.Execute(ParseExpanded(script)); err != nil {
		t.Fatalf("Execute(%q) error = %v", script, err)
	}

	want := strings.Repeat("ALPHA\n", 4)
	if got := stdout.String(); got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
	assertDebugIsolation(t, stdout.String(), dbgBuf.String())
}
