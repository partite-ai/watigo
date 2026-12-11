;; Hands the host own handles of its resource r as arguments, which the
;; host function may leave unread. See component/resource_test.go.
(component
  (import "test:x/own" (instance $i
    (export "r" (type (sub resource)))
    (export "mk" (func (result (own 0))))
    (export "take" (func (param "x" (own 0))))
    (export "take-list" (func (param "xs" (list (own 0)))))
  ))
  (alias export $i "mk" (func $mk))
  (alias export $i "take" (func $take))
  (alias export $i "take-list" (func $tl))
  (core module $mem (memory (export "m") 1))
  (core instance $mi (instantiate $mem))
  (alias core export $mi "m" (core memory $m))
  (core func $mk2 (canon lower (func $mk)))
  (core func $take2 (canon lower (func $take)))
  (core func $tl2 (canon lower (func $tl) (memory $m)))
  (core module $c
    (import "i" "mk" (func $mk (result i32)))
    (import "i" "take" (func $take (param i32)))
    (import "i" "take-list" (func $tl (param i32 i32)))
    (import "i" "m" (memory 1))
    ;; take(mk())
    (func (export "one") (call $take (call $mk)))
    ;; take-list([mk(), ... n times])
    (func (export "list") (param $n i32) (local $k i32)
      (block $done
        (loop $l
          (br_if $done (i32.ge_u (local.get $k) (local.get $n)))
          (i32.store (i32.mul (local.get $k) (i32.const 4)) (call $mk))
          (local.set $k (i32.add (local.get $k) (i32.const 1)))
          (br $l)))
      (call $tl (i32.const 0) (local.get $n))))
  (core instance $ci (instantiate $c (with "i" (instance
    (export "mk" (func $mk2))
    (export "take" (func $take2))
    (export "take-list" (func $tl2))
    (export "m" (memory $m))))))
  (func (export "one") (canon lift (core func $ci "one")))
  (func (export "list") (param "n" u32) (canon lift (core func $ci "list")))
)
