;; A "main" module others link against, as a dynamic linker links shared
;; libraries against a program (link_test.go, with linklib.wat).
(module
  (memory (export "memory") 1)
  (table (export "table") 2 funcref)
  (global (export "stack_pointer") (mut i32) (i32.const 4096))
  (global (export "data_base") i32 (i32.const 1024))
  (global (export "pi") f64 (f64.const 3.5))
  (tag $oops (export "oops") (param i32))
  (type $answer (func (result i32)))
  (type $thrower (func (param i32)))

  (func (export "load") (param i32) (result i32) (i32.load (local.get 0)))
  ;; call_answer(slot) calls the ()->i32 function at table[slot].
  (func (export "call_answer") (param i32) (result i32)
    (call_indirect (type $answer) (local.get 0)))
  ;; catch_thrown(slot, v) calls table[slot](v), which throws oops: what it
  ;; threw, or -1.
  (func (export "catch_thrown") (param i32 i32) (result i32)
    (block $caught (result i32)
      (try_table (catch $oops $caught)
        (call_indirect (type $thrower) (local.get 1) (local.get 0)))
      (return (i32.const -1))))
)
