package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRun(t *testing.T) {
	commands := map[string]*func([]string) error{
		"auth":       &runAuth,
		"dns":        &runDNS,
		"funnel":     &runFunnel,
		"hls":        &runHLS,
		"relay":      &runRelay,
		"rtmp":       &runRTMP,
		"rtsp":       &runRTSPPull,
		"rtsp-push":  &runRTSP,
		"playground": &runPlayground,
		"doctor":     &runDoctor,
		"loadgen":    &runLoadgen,
		"update":     &runUpdate,
	}
	for _, handler := range commands {
		orig := *handler
		t.Cleanup(func() { *handler = orig })
	}

	type testCase struct {
		args       []string
		err        error // what the dispatched handler returns
		wantCalled string
		wantCode   int
		wantStderr string
	}
	tests := map[string]testCase{
		"no args":         {args: []string{}, wantCode: 1, wantStderr: "Usage: qumo"},
		"unknown command": {args: []string{"badcmd"}, wantCode: 1, wantStderr: "unknown command"},
		"a handler's error": {
			args: []string{"relay", "extra"}, err: errors.New("boom"),
			wantCalled: "relay", wantCode: 1, wantStderr: "error: boom",
		},
	}
	for name := range commands {
		tests[name] = testCase{args: []string{name, "extra"}, wantCalled: name}
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var called string
			var calledArgs []string
			for cmd, handler := range commands {
				*handler = func(args []string) error {
					called, calledArgs = cmd, args
					return tt.err
				}
			}

			saved := os.Stderr
			r, w, err := os.Pipe()
			require.NoError(t, err)
			os.Stderr = w

			code := run(tt.args)

			_ = w.Close()
			var buf bytes.Buffer
			_, err = buf.ReadFrom(r)
			require.NoError(t, err)
			os.Stderr = saved

			assert.Equal(t, tt.wantCode, code)
			assert.Equal(t, tt.wantCalled, called)
			if tt.wantCalled != "" {
				assert.Equal(t, []string{"extra"}, calledArgs, "the arguments after the command")
			}
			if tt.wantStderr != "" {
				assert.Contains(t, buf.String(), tt.wantStderr)
			}
			if tt.wantCode == 0 {
				assert.NotContains(t, buf.String(), "error:")
			}
		})
	}
}

// TestMain_Subprocess exercises main() itself, which calls os.Exit, by
// re-executing the test binary as a child (see TestMain_ChildProcess).
func TestMain_Subprocess(t *testing.T) {
	tests := map[string]struct {
		args               []string // args passed to the child main (after program name)
		env                []string
		wantOutputContains []string
	}{
		"unknown command": {
			args:               []string{"badcmd"},
			wantOutputContains: []string{"unknown command", "Usage: qumo"},
		},
		"relay env validation error": {
			// cli.RunRelay fails fast when it can't load the TLS cert/key.
			// Point at a non-existent cert so the test doesn't depend on whether
			// local certs/server.crt exists.
			env:                []string{"CERT_FILE=nonexistent.crt", "KEY_FILE=nonexistent.key"},
			args:               []string{"relay"},
			wantOutputContains: []string{"failed to setup TLS", "error:"},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			out, exitErr := runChildMain(t, tt.env, tt.args...)

			require.Error(t, exitErr, "the child exits non-zero; output=%q", out)
			for _, want := range tt.wantOutputContains {
				assert.Contains(t, out, want)
			}
		})
	}
}

// runChildMain re-executes the test binary in a special child mode that calls
// main(). It returns combined stdout+stderr and any exec error.
func runChildMain(t *testing.T, extraEnv []string, args ...string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	// Use the current test binary and ask it to run only the helper test.
	cmdArgs := append([]string{"-test.run=TestMain_ChildProcess", "--"}, args...)
	cmd := exec.Command(exe, cmdArgs...)
	// Signal to the child that it should execute main().
	cmd.Env = append(os.Environ(), "QUOMO_TEST_MAIN=1")
	cmd.Env = append(cmd.Env, extraEnv...)
	b, err := cmd.CombinedOutput()
	return string(b), err
}

// TestMain_ChildProcess runs inside the spawned child test binary. When the
// QUOMO_TEST_MAIN env var is set the child will call main() with the
// arguments provided after "--" on the command line and then exit.
func TestMain_ChildProcess(t *testing.T) {
	if os.Getenv("QUOMO_TEST_MAIN") != "1" {
		return // not the helper child; let the test runner handle normal tests
	}

	// The program args are the ones runChildMain put after "--".
	progArgs := os.Args[slices.Index(os.Args, "--")+1:]
	os.Args = append([]string{"qumo"}, progArgs...)
	main()
	// main() should call os.Exit; if it returns, fail the child test.
	t.Fatalf("main() returned unexpectedly")
}
