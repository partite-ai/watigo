(module
  (import "host" "add_one" (func $add_one (param i32) (result i32)))
  (import "host" "gc_and_grow" (func $gc_and_grow (param i32) (result i32)))
  (memory (export "memory") 1 100)
  (data (i32.const 16) "hello from wasm")

  ;; Pure compute: no exits to Go.
  (func (export "add") (param i32 i32) (result i32)
    local.get 0 local.get 1 i32.add)

  ;; Calls back into Go once.
  (func (export "call_host") (param i32) (result i32)
    local.get 0 call $add_one i32.const 1 i32.add)

  ;; Calls into Go n times; Go side may GC / grow its stack.
  (func (export "call_host_n") (param i32) (result i32)
    (local $acc i32)
    (block $done
      (loop $l
        local.get 0 i32.eqz br_if $done
        local.get $acc call $gc_and_grow local.set $acc
        local.get 0 i32.const 1 i32.sub local.set 0
        br $l))
    local.get $acc)

  ;; call_host_n, computing for a while (sum_to(k)) after each call into Go:
  ;; native code that runs after an exit (exits_test.go).
  (func (export "call_host_n_busy") (param i32 i64) (result i32)
    (local $acc i32)
    (block $done
      (loop $l
        local.get 0 i32.eqz br_if $done
        local.get $acc call $gc_and_grow local.set $acc
        local.get 1 call $sum_to drop
        local.get 0 i32.const 1 i32.sub local.set 0
        br $l))
    local.get $acc)

  ;; Calls into Go once (gc_and_grow(depth)) and then, back in native code,
  ;; stores 1 at addr and spins until Go stores a nonzero word at addr+4: it
  ;; holds a goroutine in native code after an exit for as long as Go wants
  ;; (exits_test.go).
  (func (export "exit_then_spin") (param $depth i32) (param $addr i32)
    local.get $depth call $gc_and_grow drop
    local.get $addr i32.const 1 i32.store
    (loop $spin
      local.get $addr i32.load offset=4 i32.eqz br_if $spin))

  ;; memory.grow goes through the memory_grow builtin.
  (func (export "grow") (param i32) (result i32)
    local.get 0 memory.grow)

  (func (export "load8") (param i32) (result i32)
    local.get 0 i32.load8_u)

  (func (export "store32") (param i32 i32)
    local.get 0 local.get 1 i32.store)

  (func (export "trap_unreachable") unreachable)

  (func (export "div") (param i32 i32) (result i32)
    local.get 0 local.get 1 i32.div_s)

  (func $recurse (export "recurse") (param i32) (result i32)
    local.get 0 i32.const 1 i32.add call $recurse)

  ;; Infinite loop; only epoch interruption ends it.
  (func (export "spin") (loop $l br $l))

  (func $sum_to (export "sum_to") (param i64) (result i64)
    (local $acc i64)
    (block $done
      (loop $l
        local.get 0 i64.eqz br_if $done
        local.get $acc local.get 0 i64.add local.set $acc
        local.get 0 i64.const 1 i64.sub local.set 0
        br $l))
    local.get $acc)
)
