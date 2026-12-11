;; Imported by modimport.wat: a "library" linked against modimport_a's memory.
(module
  (import "env" "memory" (memory 1))
  (func (export "poke") (param i32 i32) (i32.store (local.get 0) (local.get 1)))
)
