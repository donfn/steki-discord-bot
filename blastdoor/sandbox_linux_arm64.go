//go:build linux && arm64

package blastdoor

// Linux arm64 syscall numbers (include/uapi/asm-generic/unistd.h) and
// AUDIT_ARCH_AARCH64 (linux/audit.h).
const (
	auditArch uint32 = 0xc00000b7

	sysUnshare         uintptr = 97
	sysPtrace          uintptr = 117
	sysSocket          uintptr = 198
	sysSocketpair      uintptr = 199
	sysPerfEventOpen   uintptr = 241
	sysSetns           uintptr = 268
	sysProcessVMReadv  uintptr = 270
	sysProcessVMWritev uintptr = 271
	sysBPF             uintptr = 280
	sysUserfaultfd     uintptr = 282
	sysIOUringSetup    uintptr = 425
	sysPidfdGetfd      uintptr = 438
)
