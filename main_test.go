package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tigrisdata/tigrisfs/core/cfg"
	"github.com/urfave/cli"
)

// fakeProcess mimics the kernel's rules for a process that starts as root:
// setuid always works while root, and setgid fails with EPERM once the
// process is no longer root.
type fakeProcess struct {
	uid, gid  int
	calls     []string
	setuidErr error
}

func (p *fakeProcess) setuid(uid int) error {
	p.calls = append(p.calls, "setuid")
	if p.setuidErr != nil {
		return p.setuidErr
	}
	if p.uid != 0 && uid != p.uid {
		return syscall.EPERM
	}
	p.uid = uid
	return nil
}

func (p *fakeProcess) setgid(gid int) error {
	p.calls = append(p.calls, "setgid")
	if p.uid != 0 && gid != p.gid {
		return syscall.EPERM
	}
	p.gid = gid
	return nil
}

func TestDropPrivileges(t *testing.T) {
	errFailed := errors.New("setuid failed")

	cases := []struct {
		description string
		startUID    int
		uid, gid    int
		setuidErr   error
		expectedUID int
		expectedGID int
		calls       []string
		expectErr   bool
	}{
		// Positive: both ids are dropped, group first.
		{
			description: "positive: uid and gid are both dropped",
			uid:         1000, gid: 1000,
			expectedUID: 1000, expectedGID: 1000,
			calls: []string{"setgid", "setuid"},
		},
		{
			description: "positive: different uid and gid are both dropped",
			uid:         1000, gid: 2000,
			expectedUID: 1000, expectedGID: 2000,
			calls: []string{"setgid", "setuid"},
		},
		// Negative: nothing requested, nothing changed.
		{
			description: "negative: zero uid and gid make no calls",
			uid:         0, gid: 0,
			expectedUID: 0, expectedGID: 0,
			calls: nil,
		},
		{
			description: "negative: setuid error is returned",
			uid:         1000, gid: 1000, setuidErr: errFailed,
			expectedUID: 0, expectedGID: 1000,
			calls:     []string{"setgid", "setuid"},
			expectErr: true,
		},
		// Boundary: only one of the two ids is set.
		{
			description: "boundary: only gid is dropped",
			uid:         0, gid: 1000,
			expectedUID: 0, expectedGID: 1000,
			calls: []string{"setgid"},
		},
		{
			description: "boundary: only uid is dropped",
			uid:         1000, gid: 0,
			expectedUID: 1000, expectedGID: 0,
			calls: []string{"setuid"},
		},
		{
			description: "boundary: id 1 is dropped",
			uid:         1, gid: 1,
			expectedUID: 1, expectedGID: 1,
			calls: []string{"setgid", "setuid"},
		},
		// Corner: the nobody ids, and a uid that matches the gid's number.
		{
			description: "corner: nobody/nogroup 65534 are dropped",
			uid:         65534, gid: 65534,
			expectedUID: 65534, expectedGID: 65534,
			calls: []string{"setgid", "setuid"},
		},
		{
			description: "corner: already non-root, changing group reports EPERM",
			startUID:    1000,
			uid:         1000, gid: 2000,
			expectedUID: 1000, expectedGID: 0,
			calls:     []string{"setgid"},
			expectErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			p := &fakeProcess{uid: tc.startUID, setuidErr: tc.setuidErr}
			err := dropPrivileges(tc.uid, tc.gid, p.setuid, p.setgid)
			if (err != nil) != tc.expectErr {
				t.Errorf("error = %v, expected error: %v", err, tc.expectErr)
			}
			if p.uid != tc.expectedUID || p.gid != tc.expectedGID {
				t.Errorf("uid/gid = %d/%d, expected %d/%d", p.uid, p.gid, tc.expectedUID, tc.expectedGID)
			}
			if !reflect.DeepEqual(p.calls, tc.calls) {
				t.Errorf("calls = %v, expected %v", p.calls, tc.calls)
			}
		})
	}
}

func TestCheckArgs(t *testing.T) {
	cases := []struct {
		description      string
		args             []string
		expectedShowHelp bool
		expectErr        bool
	}{
		// Positive: --help and -h show the help and are not an error.
		{
			description:      "positive: --help alone shows help",
			args:             []string{"--help"},
			expectedShowHelp: true,
		},
		{
			description:      "positive: -h alone shows help",
			args:             []string{"-h"},
			expectedShowHelp: true,
		},
		{
			description:      "positive: --help before bucket and mount point shows help instead of mounting",
			args:             []string{"--help", "bucket", "/mnt"},
			expectedShowHelp: true,
		},
		// Negative: the wrong number of arguments is an error.
		{
			description: "negative: no arguments is an error",
			args:        []string{},
			expectErr:   true,
		},
		{
			description: "negative: bucket without mount point is an error",
			args:        []string{"bucket"},
			expectErr:   true,
		},
		// Boundary: exactly two arguments, and one too many.
		{
			description: "boundary: bucket and mount point proceed",
			args:        []string{"bucket", "/mnt"},
		},
		{
			description: "boundary: three arguments is an error",
			args:        []string{"bucket", "/mnt", "extra"},
			expectErr:   true,
		},
		// Corner: --help mixed with other flags, or explicitly turned off.
		{
			description:      "corner: --help after other flags shows help",
			args:             []string{"--debug", "--help"},
			expectedShowHelp: true,
		},
		{
			description: "corner: --help=false with bucket and mount point proceeds",
			args:        []string{"--help=false", "bucket", "/mnt"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.description, func(t *testing.T) {
			var showHelp bool
			var err error
			app := cfg.NewApp()
			app.Writer = &bytes.Buffer{}
			app.ErrWriter = &bytes.Buffer{}
			app.Action = func(c *cli.Context) error {
				showHelp, err = checkArgs(c)
				return nil
			}
			if runErr := app.Run(append([]string{"tigrisfs"}, tc.args...)); runErr != nil {
				t.Fatalf("app.Run: %v", runErr)
			}
			if showHelp != tc.expectedShowHelp {
				t.Errorf("showHelp = %v, expected %v", showHelp, tc.expectedShowHelp)
			}
			if (err != nil) != tc.expectErr {
				t.Errorf("error = %v, expected error: %v", err, tc.expectErr)
			}
		})
	}
}

// mainHelperEnv carries the command line argument for the child process
// that TestHelpFlagRunsMain starts.
const mainHelperEnv = "TIGRISFS_TEST_MAIN_ARG"

// TestHelpFlagRunsMain runs the real main() in a child process with a help
// flag as its only argument. TestCheckArgs covers checkArgs, but replaces the
// app's action, so it cannot tell whether main() uses it: without the help
// handling in main(), these runs print "takes exactly two arguments" and
// exit 1.
func TestHelpFlagRunsMain(t *testing.T) {
	for _, flag := range []string{"--help", "-h"} {
		t.Run(flag, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestMainHelperProcess$")
			cmd.Env = append(os.Environ(), mainHelperEnv+"="+flag)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("main() with %s did not exit successfully: %v\n%s", flag, err, out)
			}
			if !strings.Contains(string(out), "USAGE:") {
				t.Errorf("main() with %s did not print the help:\n%s", flag, out)
			}
			if strings.Contains(string(out), "takes exactly two arguments") {
				t.Errorf("main() with %s reported an argument error:\n%s", flag, out)
			}
		})
	}
}

// TestMainHelperProcess is not a test of its own: it is main() for the child
// process that TestHelpFlagRunsMain starts.
func TestMainHelperProcess(t *testing.T) {
	arg := os.Getenv(mainHelperEnv)
	if arg == "" {
		t.Skip("only runs as the child process of TestHelpFlagRunsMain")
	}
	os.Args = []string{"tigrisfs", arg}
	main()
}

func TestFinishMountStartup(t *testing.T) {
	for _, tc := range []struct {
		name                string
		dropErr, unmountErr error
	}{
		{"ready", nil, nil},
		{"drop failed", syscall.EPERM, nil},
		{"cleanup also failed", syscall.EPERM, syscall.EBUSY},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unmounts := 0
			err := finishMountStartup(func() error { return tc.dropErr }, func() error {
				unmounts++
				return tc.unmountErr
			})
			if tc.dropErr == nil {
				if err != nil || unmounts != 0 {
					t.Fatalf("ready mount: err=%v unmounts=%d", err, unmounts)
				}
				return
			}
			if !errors.Is(err, tc.dropErr) || unmounts != 1 || (tc.unmountErr != nil && !errors.Is(err, tc.unmountErr)) {
				t.Fatalf("failed startup: err=%v unmounts=%d", err, unmounts)
			}
		})
	}
}

func TestDaemonReadiness(t *testing.T) {
	if !canDaemonize {
		t.Skip("daemon mode requires Unix")
	}
	const outcomeEnv = "TIGRISFS_TEST_DAEMON_OUTCOME"
	if outcome := os.Getenv(outcomeEnv); outcome != "" {
		d := NewDaemonizer()
		if err := d.Daemonize("stderr"); err != nil {
			os.Exit(1)
		}
		if outcome != "early exit" {
			d.NotifySuccess(outcome == "ready")
		}
		os.Exit(0)
	}
	for _, outcome := range []string{"ready", "failed", "early exit"} {
		t.Run(outcome, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDaemonReadiness$")
			cmd.Env = append(os.Environ(), outcomeEnv+"="+outcome)
			out, err := cmd.CombinedOutput()
			wantCode := 1
			if outcome == "ready" {
				wantCode = 0
			}
			if ctx.Err() != nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != wantCode {
				t.Fatalf("daemon readiness %q: err=%v, output=%s", outcome, err, out)
			}
		})
	}
}
