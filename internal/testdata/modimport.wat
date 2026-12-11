;; A component built from core modules it imports rather than embeds, as a
;; linker emits one whose big modules are compiled once and shared
;; (component/modimport_test.go). b is linked against a's memory.
(component
  (import "a" (core module $a
    (export "memory" (memory 1))
    (export "load" (func (param i32) (result i32)))))
  (import "b" (core module $b
    (import "env" "memory" (memory 1))
    (export "poke" (func (param i32 i32)))))
  (core instance $ia (instantiate $a))
  (core instance $env (export "memory" (memory $ia "memory")))
  (core instance $ib (instantiate $b (with "env" (instance $env))))
  (func (export "poke") (param "addr" u32) (param "v" u32)
    (canon lift (core func $ib "poke")))
  (func (export "load") (param "addr" u32) (result u32)
    (canon lift (core func $ia "load")))
)
