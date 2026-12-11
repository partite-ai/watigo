;; Exceptions without Wasm GC types, which Winch compiles too (winch_test.go).
(module
  (tag $e (param i32))
  (func $thrower (param i32)
    (throw $e (local.get 0)))
  ;; x+1, by way of an exception carrying x.
  (func (export "catch") (param i32) (result i32)
    (block $h (result i32)
      (try_table (catch $e $h)
        (call $thrower (local.get 0)))
      (return (i32.const -1)))
    (i32.const 1)
    (i32.add))
  ;; An exception no wasm catches.
  (func (export "throw") (param i32)
    (throw $e (local.get 0))))
