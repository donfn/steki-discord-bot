//go:build linux && (amd64 || arm64)

package blastdoor

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"syscall"
	"unsafe"
)

const (
	sandboxSupported = true
	// sandboxFailedExit tells a sandbox that could not start from a tool's own
	// failure.
	sandboxFailedExit = 125
)

// Constants from linux/prctl.h and linux/seccomp.h.
const (
	prSetDumpable   uintptr = 0x4
	prSetSeccomp    uintptr = 0x16
	prSetNoNewPrivs uintptr = 0x26

	seccompModeFilter uintptr = 0x2

	seccompRetKillProcess = 0x80000000
	seccompRetErrno       = 0x00050000
	seccompRetAllow       = 0x7fff0000

	// x32Bit marks x32 syscalls on amd64, which would otherwise slip past the
	// numbers below under numbers of their own.
	x32Bit = 0x40000000
)

// deniedSyscalls is a denylist, because the tools' needs change with their
// versions and a wrongly refused call would break every file read. It covers
// what the sandbox is for: no socket can be made, directly or through io_uring,
// and other processes cannot be reached. The rest is kernel surface these tools
// have no use for.
var deniedSyscalls = []uintptr{
	sysSocket, sysSocketpair, sysIOUringSetup,
	sysPtrace, sysProcessVMReadv, sysProcessVMWritev, sysPidfdGetfd,
	sysBPF, sysPerfEventOpen, sysUserfaultfd, sysUnshare, sysSetns,
}

func prctl(option, arg2, arg3, arg4, arg5 uintptr) error {
	_, _, errno := syscall.Syscall6(syscall.SYS_PRCTL, option, arg2, arg3, arg4, arg5, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// init turns this process into the sandbox when started for that. It runs
// before main so nothing of the service starts first, and in the test binary
// as well, which is how the tests reach it.
func init() {
	if len(os.Args) < 2 {
		return
	}
	switch os.Args[1] {
	case sandboxExecFlag:
		sandboxFatal(sandboxExec(os.Args[2:]))
	case sandboxProbeFlag:
		sandboxFatal(sandboxProbe())
		os.Exit(0)
	}
}

func sandboxFatal(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "blastdoor sandbox:", err)
		os.Exit(sandboxFailedExit)
	}
}

// sandboxExec applies the sandbox and becomes the tool. It only returns on
// failure, so a tool never runs without the filter.
func sandboxExec(args []string) error {
	if len(args) < 2 {
		return errors.New("usage: memoryKiB tool [args]")
	}
	memoryKiB, err := strconv.ParseUint(args[0], 10, 64)
	if err != nil {
		return err
	}
	path, err := exec.LookPath(args[1])
	if err != nil {
		return err
	}
	if err := installFilter(); err != nil {
		return err
	}
	limit := &syscall.Rlimit{Cur: memoryKiB << 10, Max: memoryKiB << 10}
	if err := syscall.Setrlimit(syscall.RLIMIT_AS, limit); err != nil {
		return err
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{}); err != nil {
		return err
	}
	return syscall.Exec(path, args[1:], os.Environ())
}

// sandboxProbe checks that the filter really refuses sockets on this host.
func sandboxProbe() error {
	if err := installFilter(); err != nil {
		return err
	}
	for _, family := range []int{syscall.AF_INET, syscall.AF_INET6, syscall.AF_UNIX} {
		fd, err := syscall.Socket(family, syscall.SOCK_STREAM, 0)
		if err == nil {
			syscall.Close(fd)
			return fmt.Errorf("opened a socket of family %d", family)
		}
		if !errors.Is(err, syscall.EPERM) {
			return fmt.Errorf("socket of family %d: %w, not refused by the filter", family, err)
		}
	}
	return nil
}

// installFilter applies the filter to the calling thread, the one that goes on
// to exec. Other threads of this short-lived process end at the exec.
func installFilter() error {
	runtime.LockOSThread()
	filter := seccompProgram(auditArch)
	prog := syscall.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	if err := prctl(prSetNoNewPrivs, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("no_new_privs: %w", err)
	}
	if err := prctl(prSetSeccomp, seccompModeFilter, uintptr(unsafe.Pointer(&prog)), 0, 0); err != nil {
		return fmt.Errorf("seccomp: %w", err)
	}
	runtime.KeepAlive(filter)
	runtime.KeepAlive(&prog)
	return nil
}

// seccompProgram kills a process using any other architecture's syscall
// numbers, such as 32-bit calls on amd64, refuses deniedSyscalls and allows the
// rest. seccomp_data holds the syscall number at offset 0 and the architecture
// at offset 4.
func seccompProgram(arch uint32) []syscall.SockFilter {
	stmt := func(code uint16, k uint32) syscall.SockFilter { return syscall.SockFilter{Code: code, K: k} }
	jump := func(code uint16, k uint32, jt, jf uint8) syscall.SockFilter {
		return syscall.SockFilter{Code: code, Jt: jt, Jf: jf, K: k}
	}
	const (
		load = syscall.BPF_LD | syscall.BPF_W | syscall.BPF_ABS
		ret  = syscall.BPF_RET | syscall.BPF_K
		jeq  = syscall.BPF_JMP | syscall.BPF_JEQ | syscall.BPF_K
		jge  = syscall.BPF_JMP | syscall.BPF_JGE | syscall.BPF_K
	)
	prog := []syscall.SockFilter{
		stmt(load, 4),
		jump(jeq, arch, 1, 0),
		stmt(ret, seccompRetKillProcess),
		stmt(load, 0),
		jump(jge, x32Bit, 0, 1),
		stmt(ret, seccompRetKillProcess),
	}
	for _, nr := range deniedSyscalls {
		prog = append(prog, jump(jeq, uint32(nr), 0, 1), stmt(ret, seccompRetErrno|uint32(syscall.EPERM)))
	}
	return append(prog, stmt(ret, seccompRetAllow))
}

// HardenProcess keeps the tools away from the server itself. They run as the
// same user, so without this one could open /proc/<server>/mem and carry on
// with the server's network access.
func HardenProcess() error {
	return prctl(prSetDumpable, 0, 0, 0, 0)
}
