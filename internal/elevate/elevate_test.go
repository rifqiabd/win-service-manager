package elevate

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	helperArg      = "elevate-helper"
	helperExitCode = 7
)

// TestMain lets the test binary stand in for the application, because
// RelaunchElevated and RunAttached both start the current executable.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch first := os.Args[1]; {
		case first == helperArg:
			os.Exit(helperLauncher())
		case strings.HasPrefix(first, "-"+AttachFlag+"="):
			os.Exit(helperBroker(strings.TrimPrefix(first, "-"+AttachFlag+"=")))
		case first == "-no-elevate":
			os.Exit(helperApp(os.Args[3], os.Args[4]))
		}
	}
	os.Exit(m.Run())
}

// helperLauncher plays the process the user started in a terminal.
func helperLauncher() int {
	conin, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
	if err != nil {
		return 101
	}
	conout, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if err != nil {
		return 102
	}
	os.Stdin, os.Stdout = conin, conout

	code, err := RelaunchElevated()
	if err != nil {
		return 103
	}
	return code
}

func helperBroker(pid string) int {
	owner, err := strconv.ParseUint(pid, 10, 32)
	if err != nil {
		return 104
	}
	code, err := RunAttached(uint32(owner), os.Args[2:])
	if err != nil {
		return 105
	}
	return code
}

// helperApp plays the TUI: it records its extra argument and the processes
// that share its console.
func helperApp(report, extra string) int {
	if !isConsole(os.Stdin) || !isConsole(os.Stdout) {
		return 106
	}
	pids := make([]uint32, 32)
	n, _, _ := kernel32.NewProc("GetConsoleProcessList").Call(
		uintptr(unsafe.Pointer(&pids[0])), uintptr(len(pids)))
	if n == 0 || int(n) > len(pids) {
		return 107
	}
	if err := os.WriteFile(report, []byte(fmt.Sprintf("%s\n%v", extra, pids[:n])), 0o600); err != nil {
		return 108
	}
	return helperExitCode
}

func TestRelaunchElevatedStaysOnCallersConsole(t *testing.T) {
	if !IsElevated() {
		t.Skip("needs an elevated process, otherwise a UAC prompt would appear")
	}

	const extra = `two words "quoted"`
	report := filepath.Join(t.TempDir(), "report.txt")
	cmd := exec.Command(os.Args[0], helperArg, report, extra)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NEW_CONSOLE,
	}
	err := cmd.Run()
	if cmd.ProcessState == nil {
		t.Fatalf("start launcher: %v", err)
	}
	if code := cmd.ProcessState.ExitCode(); code != helperExitCode {
		t.Fatalf("exit code = %d, want %d", code, helperExitCode)
	}

	data, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	gotExtra, pids, _ := strings.Cut(string(data), "\n")
	if gotExtra != extra {
		t.Errorf("argument = %q, want %q", gotExtra, extra)
	}
	launcher := strconv.Itoa(cmd.ProcessState.Pid())
	found := false
	for _, pid := range strings.Fields(strings.Trim(pids, "[]")) {
		found = found || pid == launcher
	}
	if !found {
		t.Errorf("console processes %s do not include the launcher (pid %s)", pids, launcher)
	}
}
