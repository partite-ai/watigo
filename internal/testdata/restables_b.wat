;; As restables_a, with resource q first: r's handle table is the second
;; (index 1). See component/linkcheck_test.go.
(component
  (import "test:x/i" (instance $i
    (export "q" (type (sub resource)))
    (export "r" (type (sub resource)))
    (export "mq" (func (result (own 0))))
    (export "mk" (func (result (own 1))))
    (export "f" (func (param "x" (borrow 1)) (result u32)))
  ))
  (alias export $i "mq" (func $mq))
  (alias export $i "mk" (func $mk))
  (alias export $i "f" (func $f))
  (core func $mq2 (canon lower (func $mq)))
  (core func $mk2 (canon lower (func $mk)))
  (core func $f2 (canon lower (func $f)))
  (core module $m
    (import "i" "mq" (func $mq (result i32)))
    (import "i" "mk" (func $mk (result i32)))
    (import "i" "f" (func $f (param i32) (result i32)))
    (func (export "run") (result i32) (call $f (call $mk))))
  (core instance $ci (instantiate $m (with "i" (instance (export "mq" (func $mq2)) (export "mk" (func $mk2)) (export "f" (func $f2))))))
  (func (export "run") (result u32) (canon lift (core func $ci "run")))
)
