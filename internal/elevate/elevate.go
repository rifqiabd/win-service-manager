// Package elevate provides Windows UAC elevation helpers.
package elevate

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	seeMaskNoCloseProcess = 0x00000040
	seeMaskNoAsync        = 0x00000100

	// AttachFlag is the internal command-line flag that tells the elevated
	// copy which process owns the console it should attach to.
	AttachFlag = "attach-console"
)

// ErrCancelled is returned when the user dismisses the UAC prompt.
var ErrCancelled = errors.New("elevation cancelled by user")

var (
	shell32  = windows.NewLazySystemDLL("shell32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")
	user32   = windows.NewLazySystemDLL("user32.dll")

	procShellExecuteExW  = shell32.NewProc("ShellExecuteExW")
	procAttachConsole    = kernel32.NewProc("AttachConsole")
	procAllocConsole     = kernel32.NewProc("AllocConsole")
	procFreeConsole      = kernel32.NewProc("FreeConsole")
	procGetConsoleWindow = kernel32.NewProc("GetConsoleWindow")
	procShowWindow       = user32.NewProc("ShowWindow")
)

// shellExecuteInfo mirrors SHELLEXECUTEINFOW.
type shellExecuteInfo struct {
	size       uint32
	mask       uint32
	hwnd       uintptr
	verb       *uint16
	file       *uint16
	parameters *uint16
	directory  *uint16
	show       int32
	instApp    uintptr
	idList     uintptr
	class      *uint16
	keyClass   uintptr
	hotKey     uint32
	icon       uintptr
	process    windows.Handle
}

// IsElevated reports whether the current process is running with an
// administrator token.
func IsElevated() bool {
	var sid *windows.SID
	err := windows.AllocateAndInitializeSid(
		&windows.SECURITY_NT_AUTHORITY,
		2,
		windows.SECURITY_BUILTIN_DOMAIN_RID,
		windows.DOMAIN_ALIAS_RID_ADMINS,
		0, 0, 0, 0, 0, 0,
		&sid,
	)
	if err != nil {
		return false
	}
	defer windows.FreeSid(sid)

	member, err := windows.GetCurrentProcessToken().IsMember(sid)
	if err != nil {
		return false
	}
	return member
}

// RelaunchElevated runs a new copy of the current executable through the UAC
// "runas" verb and returns its exit code.
//
// Windows always gives a "runas" process its own console. When we are running
// in a terminal, the elevated copy is therefore started hidden and told to
// attach to our console (see RunAttached), and this call blocks until it exits
// so the shell does not compete with it for input. When stdin or stdout is not
// a console there is nothing to attach to, so the copy gets its own window and
// this call returns immediately.
func RelaunchElevated() (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, fmt.Errorf("resolve executable: %w", err)
	}

	cwd, err := os.Getwd()
	if err != nil {
		cwd = filepath.Dir(exe)
	}

	// If the new copy is somehow still not elevated, -no-elevate stops it from
	// asking again and spawning copies forever.
	args := append([]string{"-no-elevate"}, os.Args[1:]...)
	inline := isConsole(os.Stdin) && isConsole(os.Stdout)
	show := int32(windows.SW_SHOWNORMAL)
	if inline {
		show = windows.SW_HIDE
		args = append([]string{fmt.Sprintf("-%s=%d", AttachFlag, os.Getpid())}, os.Args[1:]...)
	}

	process, err := shellExecuteRunas(exe, joinArgs(args), cwd, show)
	if err != nil {
		return 0, err
	}
	if process == 0 {
		return 0, nil
	}
	defer windows.CloseHandle(process)
	if !inline {
		return 0, nil
	}

	defer holdInterrupts()()

	if _, err := windows.WaitForSingleObject(process, windows.INFINITE); err != nil {
		return 0, fmt.Errorf("wait for elevated process: %w", err)
	}
	var code uint32
	if err := windows.GetExitCodeProcess(process, &code); err != nil {
		return 0, fmt.Errorf("read elevated exit code: %w", err)
	}
	return int(code), nil
}

// RunAttached is the elevated half of RelaunchElevated. It swaps the hidden
// console for the one owned by pid, runs the application there with args, and
// returns its exit code.
//
// The application runs as a child process because the Go runtime and the TUI
// libraries capture the standard handles at startup, before the switch.
func RunAttached(pid uint32, args []string) (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, fmt.Errorf("resolve executable: %w", err)
	}

	procFreeConsole.Call()
	if ok, _, _ := procAttachConsole.Call(uintptr(pid)); ok == 0 {
		// The original console is unreachable: fall back to a separate window.
		if ok, _, callErr := procAllocConsole.Call(); ok == 0 {
			return 0, fmt.Errorf("allocate console: %w", callErr)
		}
		// This process was started hidden, and a new console inherits that.
		if hwnd, _, _ := procGetConsoleWindow.Call(); hwnd != 0 {
			procShowWindow.Call(hwnd, windows.SW_SHOWNORMAL)
		}
	}

	conin, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
	if err != nil {
		return 0, fmt.Errorf("open console input: %w", err)
	}
	defer conin.Close()
	conout, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if err != nil {
		return 0, fmt.Errorf("open console output: %w", err)
	}
	defer conout.Close()

	defer holdInterrupts()()

	// -no-elevate guarantees the child never asks for elevation again.
	cmd := exec.Command(exe, append([]string{"-no-elevate"}, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = conin, conout, conout
	err = cmd.Run()

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), nil
	}
	if err != nil {
		fmt.Fprintf(conout, "Failed to start elevated process: %v\n", err)
		return 0, fmt.Errorf("start elevated process: %w", err)
	}
	return 0, nil
}

// holdInterrupts keeps this process alive on Ctrl+C, which Windows delivers to
// every process on the console; only the TUI should act on it. signal.Ignore
// does not do this on Windows: the default handler still ends the process.
func holdInterrupts() (release func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt)
	return func() { signal.Stop(ch) }
}

func isConsole(f *os.File) bool {
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(f.Fd()), &mode) == nil
}

func joinArgs(args []string) string {
	escaped := make([]string, len(args))
	for i, arg := range args {
		escaped[i] = syscall.EscapeArg(arg)
	}
	return strings.Join(escaped, " ")
}

// shellExecuteRunas launches file elevated and returns its process handle.
func shellExecuteRunas(file, params, dir string, show int32) (windows.Handle, error) {
	info := shellExecuteInfo{
		mask: seeMaskNoCloseProcess | seeMaskNoAsync,
		show: show,
	}
	info.size = uint32(unsafe.Sizeof(info))

	for _, field := range []struct {
		dst   **uint16
		value string
	}{
		{&info.verb, "runas"},
		{&info.file, file},
		{&info.parameters, params},
		{&info.directory, dir},
	} {
		ptr, err := windows.UTF16PtrFromString(field.value)
		if err != nil {
			return 0, fmt.Errorf("encode %q: %w", field.value, err)
		}
		*field.dst = ptr
	}

	if ok, _, callErr := procShellExecuteExW.Call(uintptr(unsafe.Pointer(&info))); ok == 0 {
		if errors.Is(callErr, windows.ERROR_CANCELLED) {
			return 0, ErrCancelled
		}
		return 0, fmt.Errorf("ShellExecuteExW failed: %w", callErr)
	}
	return info.process, nil
}
