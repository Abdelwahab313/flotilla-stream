package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/Abdelwahab313/flotilla-stream/simulator/roadgraph"
)

const runMainEnv = "SIMULATOR_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestUnknownDistrictExitsNonZero(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-district=zamalek")
	cmd.Env = append(os.Environ(), runMainEnv+"=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() == 0 {
		t.Fatalf("exit: %v, want a non-zero exit code; stderr:\n%s", err, stderr.String())
	}
	for _, d := range append(roadgraph.Districts(), "zamalek") {
		if !strings.Contains(stderr.String(), d) {
			t.Errorf("stderr does not name %q:\n%s", d, stderr.String())
		}
	}
	t.Logf("exit code %d, stderr: %s", exit.ExitCode(), strings.TrimSpace(stderr.String()))
}
