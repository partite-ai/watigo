;; Imports test:x/i@0.1.1's f, (u32) -> u32. See component/linkcheck_test.go.
(component
  (import "test:x/i@0.1.1" (instance (export "f" (func (param "x" u32) (result u32)))))
)
