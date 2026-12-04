;; Returns 1 if it catches what the forwarder's call throws, 0 if nothing was thrown.
(module
  (import "forwarder" "forward" (func $forward))
  (func (export "run") (result i32)
    (block $caught
      (try_table (catch_all $caught) (call $forward))
      (return (i32.const 0)))
    (i32.const 1)))
