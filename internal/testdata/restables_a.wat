;; Imports resource r and functions of it: r's handle table is the
;; component's first (index 0). See component/linkcheck_test.go.
(component
  (import "test:x/i" (instance $i
    (export "r" (type (sub resource)))
    (export "mk" (func (result (own 0))))
    (export "f" (func (param "x" (borrow 0)) (result u32)))
  ))
  (alias export $i "mk" (func $mk))
  (alias export $i "f" (func $f))
  (core func $mk2 (canon lower (func $mk)))
  (core func $f2 (canon lower (func $f)))
  (core module $m
    (import "i" "mk" (func $mk (result i32)))
    (import "i" "f" (func $f (param i32) (result i32)))
    (func (export "run") (result i32) (call $f (call $mk))))
  (core instance $ci (instantiate $m (with "i" (instance (export "mk" (func $mk2)) (export "f" (func $f2))))))
  (func (export "run") (result u32) (canon lift (core func $ci "run")))
)
