//go:build !watigo_nocompiler

package main

func Example() {
	main()
	// Output:
	//   [debug] greeting #1: Gopher
	// Howdy, Gopher!
	//   [debug] greeting #2: Ferris
	// Howdy, Ferris!
	// 4 words, 16 letters
	//   [warn] analyze: blank text
	// analyze failed: nothing to analyze
	// greeted 2
}
