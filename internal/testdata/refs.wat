;; GC references passed between Go and wasm as Refs (refs_test.go).
(module
  (type $node (struct (field $val i64) (field $next (mut (ref null $node)))))
  (type $other (struct (field f32)))
  (type $bytes (array (mut i8)))
  (tag $oops (param i64))

  ;; echo(r) is r, from Go.
  (import "host" "echo" (func $echo (param externref) (result externref)))
  ;; node(v) is a node holding v, from Go.
  (import "host" "node" (func $node (param i64) (result (ref null $node))))

  (global $held (mut externref) (ref.null extern))

  (func (export "same") (param externref) (result externref) (local.get 0))
  (func (export "hold") (param externref) (global.set $held (local.get 0)))
  (func (export "held") (result externref) (global.get $held))
  (func (export "is_null") (param anyref) (result i32) (ref.is_null (local.get 0)))
  (func (export "via_echo") (param externref) (result externref) (call $echo (local.get 0)))

  (func (export "make_node") (param $v i64) (result (ref $node))
    (struct.new $node (local.get $v) (ref.null $node)))
  (func (export "make_other") (result (ref $other)) (struct.new $other (f32.const 1)))
  ;; val(n) traps if n is null; val_nn's parameter can't be null.
  (func (export "val") (param (ref null $node)) (result i64) (struct.get $node $val (local.get 0)))
  (func (export "val_nn") (param (ref $node)) (result i64) (struct.get $node $val (local.get 0)))

  ;; sum_nodes(n) sums node(1) .. node(n).
  (func (export "sum_nodes") (param $n i32) (result i64)
    (local $sum i64)
    (block $done
      (loop $next
        (br_if $done (i32.eqz (local.get $n)))
        (local.set $sum (i64.add (local.get $sum)
          (struct.get $node $val (call $node (i64.extend_i32_u (local.get $n))))))
        (local.set $n (i32.sub (local.get $n) (i32.const 1)))
        (br $next)))
    (local.get $sum))

  ;; churn(n) allocates n 64-byte arrays, all garbage: collections.
  (func (export "churn") (param $n i32)
    (block $done
      (loop $next
        (br_if $done (i32.eqz (local.get $n)))
        (drop (array.new_default $bytes (i32.const 64)))
        (local.set $n (i32.sub (local.get $n) (i32.const 1)))
        (br $next))))

  ;; caught(v) is the exception throwing v makes; payload(e) is its v;
  ;; rethrow(e) throws it.
  (func (export "caught") (param $v i64) (result exnref)
    (block $h (result exnref)
      (try_table (catch_all_ref $h) (throw $oops (local.get $v)))
      (unreachable)))
  (func (export "payload") (param exnref) (result i64)
    (block $h (result i64)
      (try_table (catch $oops $h) (throw_ref (local.get 0)))
      (unreachable)))
  (func (export "rethrow") (param exnref) (throw_ref (local.get 0)))
)
