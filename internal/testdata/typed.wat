;; Typed host functions, funcrefs as Refs, 32-bit results, and table growth
;; (calls_test.go).
(module
  (type $ii (func (param i32) (result i32)))
  ;; pick(i) returns a funcref the host holds; apply(f, x) calls f(x).
  (import "host" "pick" (func $pick (param i32) (result funcref)))
  (import "host" "apply" (func $apply (param funcref i32) (result i32)))

  (table $fns 2 funcref)
  (elem (table $fns) (i32.const 0) func $double $triple)
  ;; Where call puts the function it calls.
  (table $scratch 1 funcref)
  (table $growable (export "growable") 0 funcref)
  (global (export "fn") (mut funcref) (ref.func $double))

  (func $double (type $ii) (i32.mul (local.get 0) (i32.const 2)))
  (func $triple (type $ii) (i32.mul (local.get 0) (i32.const 3)))

  ;; get(i) is function i of $fns: double or triple.
  (func (export "get") (param i32) (result funcref) (table.get $fns (local.get 0)))

  ;; call(f, x) is f(x).
  (func (export "call") (param funcref i32) (result i32)
    (table.set $scratch (i32.const 0) (local.get 0))
    (call_indirect $scratch (type $ii) (local.get 1) (i32.const 0)))

  ;; via_host(i, x) is the host's function i applied to x by the host.
  (func (export "via_host") (param i32 i32) (result i32)
    (call $apply (call $pick (local.get 0)) (local.get 1)))

  ;; The result is written over the first argument's slot: a 32-bit
  ;; result must not keep its upper half.
  (func (export "narrow") (param i64 i32) (result i32) (local.get 1))
  (func (export "narrow_f32") (param i64 f32) (result f32) (local.get 1))

  ;; grow(n) grows $growable by n nulls: its old size, or -1.
  (func (export "grow") (param i32) (result i32)
    (table.grow $growable (ref.null func) (local.get 0))))
