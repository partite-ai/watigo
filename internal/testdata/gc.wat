;; Wasm GC and exceptions, for gc_test.go: objects that must survive
;; collections, including collections in calls nested through Go.
(module
  (type $node (struct (field $val i64) (field $next (mut (ref null $node)))))
  (type $bytes (array (mut i8)))
  (tag $oops (param i64))

  ;; nest(i) calls back into this instance from Go.
  (import "host" "nest" (func $nest (param i32)))

  ;; churn(n) allocates n 64-byte arrays, all garbage.
  (func (export "churn") (param $n i32)
    (block $done
      (loop $next
        (br_if $done (i32.eqz (local.get $n)))
        (drop (array.new_default $bytes (i32.const 64)))
        (local.set $n (i32.sub (local.get $n) (i32.const 1)))
        (br $next))))

  ;; list(n, every) builds a list of the values 1..n, held only by this
  ;; frame, calling nest after every `every` nodes, then sums it: n(n+1)/2
  ;; if every node survived the collections nest causes.
  (func (export "list") (param $n i32) (param $every i32) (result i64)
    (local $head (ref null $node)) (local $i i32) (local $sum i64)
    (block $built
      (loop $next
        (br_if $built (i32.ge_u (local.get $i) (local.get $n)))
        (local.set $i (i32.add (local.get $i) (i32.const 1)))
        (local.set $head (struct.new $node (i64.extend_i32_u (local.get $i)) (local.get $head)))
        (if (i32.eqz (i32.rem_u (local.get $i) (local.get $every)))
          (then (call $nest (local.get $i))))
        (br $next)))
    (block $summed
      (loop $next
        (br_if $summed (ref.is_null (local.get $head)))
        (local.set $sum (i64.add (local.get $sum) (struct.get $node $val (local.get $head))))
        (local.set $head (struct.get $node $next (local.get $head)))
        (br $next)))
    (local.get $sum))

  ;; cycles(n) makes n garbage two-node cycles.
  (func (export "cycles") (param $n i32)
    (local $a (ref null $node))
    (block $done
      (loop $next
        (br_if $done (i32.eqz (local.get $n)))
        (local.set $a (struct.new $node (i64.const 0) (ref.null $node)))
        (struct.set $node $next (local.get $a) (struct.new $node (i64.const 1) (local.get $a)))
        (local.set $n (i32.sub (local.get $n) (i32.const 1)))
        (br $next))))

  ;; catch(v) throws v and catches it: v+1.
  (func (export "catch") (param $v i64) (result i64)
    (i64.add
      (block $caught (result i64)
        (try_table (catch $oops $caught) (throw $oops (local.get $v)))
        (unreachable))
      (i64.const 1)))

  ;; throw(v) throws v, uncaught.
  (func (export "throw") (param $v i64) (throw $oops (local.get $v)))

  ;; catch_nest(i) catches what nest(i) throws: -1 if it throws.
  (func (export "catch_nest") (param $i i32) (result i64)
    (block $caught (result i64)
      (try_table (catch $oops $caught) (call $nest (local.get $i)))
      (return (i64.const 0)))
    (drop)
    (i64.const -1))
)
