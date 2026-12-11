//go:build !watigo_nocompiler

package main

func Example() {
	main()
	// Output:
	// fib(10) = 55
	// fib(50) = 12586269025
	// fib(90) = 2880067194370816120
	// guest logs "HELLO FROM GO"
	// memory now holds "HELLO FROM GO"
	// trap: out of bounds memory access
}
