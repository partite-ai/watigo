//go:build !watigo_nocompiler

package main

func Example() {
	main()
	// Output:
	// request 0:
	//   [debug] greeting #1: Ada
	//   Hello, Ada!
	//   greeted 1
	// request 1:
	//   [debug] greeting #1: Claude
	//   Bonjour, Claude!
	//   [debug] greeting #2: Simone
	//   Bonjour, Simone!
	//   greeted 2
	// request 2:
	//   [debug] greeting #1: Frida
	//   Hola, Frida!
	//   [debug] greeting #2: Pablo
	//   Hola, Pablo!
	//   [debug] greeting #3: Rosalía
	//   Hola, Rosalía!
	//   greeted 3
	// request 3:
	//   [debug] greeting #1: Grete
	//   Hallo, Grete!
	//   [debug] greeting #2: Max
	//   Hallo, Max!
	//   [debug] greeting #3: Emmy
	//   Hallo, Emmy!
	//   [debug] greeting #4: Kurt
	//   Hallo, Kurt!
	//   greeted 4
}
