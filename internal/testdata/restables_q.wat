;; Imports f with a borrow of resource q, rather than r. See
;; component/linkcheck_test.go.
(component
  (import "test:x/i" (instance $i
    (export "q" (type (sub resource)))
    (export "mq" (func (result (own 0))))
    (export "f" (func (param "x" (borrow 0)) (result u32)))
  ))
  (alias export $i "mq" (func $mq))
  (alias export $i "f" (func $f))
  (core func $mq2 (canon lower (func $mq)))
  (core func $f2 (canon lower (func $f)))
  (core module $m
    (import "i" "mq" (func $mq (result i32)))
    (import "i" "f" (func $f (param i32) (result i32)))
    (func (export "run") (result i32) (call $f (call $mq))))
  (core instance $ci (instantiate $m (with "i" (instance (export "mq" (func $mq2)) (export "f" (func $f2))))))
  (func (export "run") (result u32) (canon lift (core func $ci "run")))
)
