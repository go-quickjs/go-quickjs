//go:build quickjs_jit && !android && !ios

#include "textflag.h"

// libSystem's functions the arena calls on darwin (memory_darwin.go,
// fetchsync_darwin_arm64.go), by trampolines, as golang.org/x/sys/unix
// reaches libSystem's: no cgo.

TEXT libc_pthread_jit_write_protect_np_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_pthread_jit_write_protect_np(SB)
GLOBL	·libc_pthread_jit_write_protect_np_trampoline_addr(SB), RODATA, $8
DATA	·libc_pthread_jit_write_protect_np_trampoline_addr(SB)/8, $libc_pthread_jit_write_protect_np_trampoline<>(SB)

TEXT libc_sys_icache_invalidate_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_sys_icache_invalidate(SB)
GLOBL	·libc_sys_icache_invalidate_trampoline_addr(SB), RODATA, $8
DATA	·libc_sys_icache_invalidate_trampoline_addr(SB)/8, $libc_sys_icache_invalidate_trampoline<>(SB)

TEXT libc_task_self_trap_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_task_self_trap(SB)
GLOBL	·libc_task_self_trap_trampoline_addr(SB), RODATA, $8
DATA	·libc_task_self_trap_trampoline_addr(SB)/8, $libc_task_self_trap_trampoline<>(SB)

TEXT libc_task_threads_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_task_threads(SB)
GLOBL	·libc_task_threads_trampoline_addr(SB), RODATA, $8
DATA	·libc_task_threads_trampoline_addr(SB)/8, $libc_task_threads_trampoline<>(SB)

TEXT libc_thread_get_state_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_thread_get_state(SB)
GLOBL	·libc_thread_get_state_trampoline_addr(SB), RODATA, $8
DATA	·libc_thread_get_state_trampoline_addr(SB)/8, $libc_thread_get_state_trampoline<>(SB)

TEXT libc_mach_port_deallocate_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_mach_port_deallocate(SB)
GLOBL	·libc_mach_port_deallocate_trampoline_addr(SB), RODATA, $8
DATA	·libc_mach_port_deallocate_trampoline_addr(SB)/8, $libc_mach_port_deallocate_trampoline<>(SB)

TEXT libc_vm_deallocate_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_vm_deallocate(SB)
GLOBL	·libc_vm_deallocate_trampoline_addr(SB), RODATA, $8
DATA	·libc_vm_deallocate_trampoline_addr(SB)/8, $libc_vm_deallocate_trampoline<>(SB)
