//go:build linux && amd64

package blastdoor

// Linux x86_64 syscall numbers (arch/x86/entry/syscalls/syscall_64.tbl) and
// AUDIT_ARCH_X86_64 (linux/audit.h).
const (
	auditArch uint32 = 0xc000003e

	sysSocket          uintptr = 41
	sysSocketpair      uintptr = 53
	sysPtrace          uintptr = 101
	sysUnshare         uintptr = 272
	sysPerfEventOpen   uintptr = 298
	sysSetns           uintptr = 308
	sysProcessVMReadv  uintptr = 310
	sysProcessVMWritev uintptr = 311
	sysBPF             uintptr = 321
	sysUserfaultfd     uintptr = 323
	sysIOUringSetup    uintptr = 425
	sysPidfdGetfd      uintptr = 438
)
