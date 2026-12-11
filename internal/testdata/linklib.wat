;; A "library" linked against linkmain.wat: it imports main's memory,
;; table, globals and tag, and a host function, and installs its functions
;; in main's table (link_test.go).
(module
  (import "main" "memory" (memory 1))
  (import "main" "table" (table 2 funcref))
  (import "main" "stack_pointer" (global $sp (mut i32)))
  (import "main" "data_base" (global $base i32))
  (import "main" "oops" (tag $oops (param i32)))
  (import "main" "load" (func $load (param i32) (result i32)))
  (import "host" "seven" (func $seven (result i32)))

  (data (global.get $base) "\2a\00\00\00")
  ;; Slots 2 and 3: past main's two, in room Go grew the table by.
  (elem (i32.const 2) func $answer $throw_it)

  ;; answer() = main's load(data_base), 42, + host seven(), 7.
  (func $answer (result i32)
    (i32.add (call $load (global.get $base)) (call $seven)))
  (func $throw_it (param i32) (throw $oops (local.get 0)))
  ;; push(n) moves main's stack pointer down by n: its new value.
  (func (export "push") (param i32) (result i32)
    (global.set $sp (i32.sub (global.get $sp) (local.get 0)))
    (global.get $sp))
  (global (export "lib_data") i32 (i32.const 2048))
)
