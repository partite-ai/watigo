;; The core module examples/core runs. Regenerate shout.wasm with go generate.
(module
  ;; log(ptr, len) logs the string at ptr: implemented in Go.
  (import "env" "log" (func $log (param i32 i32)))

  (memory (export "memory") 1)

  ;; The next free byte of memory.
  (global $heap (mut i32) (i32.const 1024))

  ;; alloc returns n bytes of memory, for the host to write to. Nothing is
  ;; freed: memory goes with the instance.
  (func (export "alloc") (param $n i32) (result i32)
    (local $p i32)
    (local.set $p (global.get $heap))
    (global.set $heap (i32.add (global.get $heap) (local.get $n)))
    (local.get $p))

  ;; fib returns the nth Fibonacci number.
  (func (export "fib") (param $n i64) (result i64)
    (local $a i64) (local $b i64)
    (local.set $b (i64.const 1))
    (block $done
      (loop $next
        (br_if $done (i64.eqz (local.get $n)))
        (local.set $b (i64.add (local.get $a) (local.get $b)))
        (local.set $a (i64.sub (local.get $b) (local.get $a)))
        (local.set $n (i64.sub (local.get $n) (i64.const 1)))
        (br $next)))
    (local.get $a))

  ;; shout upper-cases the n ASCII bytes at p, in place, and logs them.
  (func (export "shout") (param $p i32) (param $n i32)
    (local $i i32) (local $c i32)
    (block $done
      (loop $next
        (br_if $done (i32.ge_u (local.get $i) (local.get $n)))
        (local.set $c (i32.load8_u (i32.add (local.get $p) (local.get $i))))
        (if (i32.lt_u (i32.sub (local.get $c) (i32.const 97)) (i32.const 26)) ;; 'a' to 'z'
          (then
            (i32.store8 (i32.add (local.get $p) (local.get $i))
              (i32.sub (local.get $c) (i32.const 32)))))
        (local.set $i (i32.add (local.get $i) (i32.const 1)))
        (br $next)))
    (call $log (local.get $p) (local.get $n)))
)
