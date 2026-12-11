//go:build !watigo_nocompiler

package main

func Example() {
	main()
	// Output:
	// analyze: func(text: string) -> result<record { words: u32, letters: u32 }, string>
	// bad binding: component: Bind example:plugin/greeter#greet: parameter name: Go type int does not map to string
	//   [debug] greeting #1: Gopher
	// Hi, Gopher!
	// 5 words, 19 letters
	//   [warn] analyze: blank text
	// analyze failed: nothing to analyze
	// map[string]interface {} map[letters:9 words:3]
}
