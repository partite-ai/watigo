;; Results the canonical ABI has rules for. See component/linkcheck_test.go.
(component
  (core module $m
    (memory (export "mem") 1)
    ;; "hi" at 1, an odd address; its pointer and length at 16.
    (data (i32.const 1) "hi")
    (data (i32.const 16) "\01\00\00\00\02\00\00\00")
    ;; Flags a and b, with every other bit set too.
    (func (export "flags") (result i32) (i32.const -1))
    (func (export "str") (result i32) (i32.const 16)))
  (core instance $i (instantiate $m))
  (type $fl (flags "a" "b"))
  (export $fle "fl" (type $fl))
  (func (export "flags") (result $fle) (canon lift (core func $i "flags")))
  (func (export "latin1-utf16") (result string)
    (canon lift (core func $i "str") (memory $i "mem") string-encoding=latin1+utf16))
)
