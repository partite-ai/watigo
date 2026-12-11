//go:build (arm64 || amd64) && darwin

#include "textflag.h"

// libc's sigaction (signals_darwin.go).
TEXT sigactionTrampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_sigaction(SB)

GLOBL	·sigactionTrampoline(SB), RODATA, $8
DATA	·sigactionTrampoline(SB)/8, $sigactionTrampoline<>(SB)
