;; Imports test:x/i@0.1.1's f, (string) -> u32. See component/linkcheck_test.go.
(component
  (import "test:x/i@0.1.1" (instance (export "f" (func (param "x" string) (result u32)))))
)
