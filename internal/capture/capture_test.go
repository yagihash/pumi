package capture

import (
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestRunKeepsTheOutput(t *testing.T) {
	out, errOut, err := Run(exec.Command("sh", "-c", "printf abc; printf def >&2"), 3, 3)
	if err != nil || string(out) != "abc" || string(errOut) != "def" {
		t.Fatalf("out=%q stderr=%q err=%v, want output of exactly the limit kept", out, errOut, err)
	}
}

func TestRunReturnsTheErrorOfTheCommand(t *testing.T) {
	out, errOut, err := Run(exec.Command("sh", "-c", "echo partial; echo why >&2; exit 3"), 100, 100)
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 3 || string(out) != "partial\n" || string(errOut) != "why\n" {
		t.Fatalf("out=%q stderr=%q err=%v, want the exit status 3 with what the command wrote", out, errOut, err)
	}
}

// A command that writes too much is killed, even one that would go on for long after it: it writes over the limit,
// ignores that nobody reads any more, and sleeps.
func TestRunKillsACommandThatWritesTooMuch(t *testing.T) {
	cmd := exec.Command("sh", "-c", `trap "" PIPE; head -c 100000 /dev/zero; exec sleep 60`)
	begin := time.Now()
	out, _, err := Run(cmd, 1000, 1000)
	if !errors.Is(err, ErrTooLong) || out != nil {
		t.Fatalf("out=%d bytes err=%v, want ErrTooLong and no output: a part must not pass for the whole", len(out), err)
	}
	if d := time.Since(begin); d > 20*time.Second {
		t.Fatalf("Run took %v: the command was not killed", d)
	}
}

func TestRunReturnsNoPartOfAnOutputThatIsTooLong(t *testing.T) {
	out, _, err := Run(exec.Command("sh", "-c", "echo first; sleep 0.3; head -c 5000 /dev/zero"), 1000, 1000)
	if !errors.Is(err, ErrTooLong) || out != nil {
		t.Fatalf("out=%d bytes err=%v, want ErrTooLong and no output", len(out), err)
	}
}

func TestRunDropsTheRestOfTheStandardError(t *testing.T) {
	out, errOut, err := Run(exec.Command("sh", "-c", "head -c 100000 /dev/zero | tr '\\0' e >&2; echo done"), 100, 1000)
	if err != nil || string(out) != "done\n" || string(errOut) != strings.Repeat("e", 1000) {
		t.Fatalf("out=%q stderr=%d bytes err=%v, want the command to end well with the first 1000 bytes of its standard error", out, len(errOut), err)
	}
}
