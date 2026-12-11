package rt

// readCTR returns CTR_EL0 (asm_linux_arm64.s). Linux lets user code read it
// (or emulates the read).
func readCTR() uint64

func init() {
	ctr := readCTR()
	dcacheLine = 4 << ((ctr >> 16) & 0xf) // DminLine, log2 of words
	icacheLine = 4 << (ctr & 0xf)         // IminLine
}
