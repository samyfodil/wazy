;; Returns 1 if it catches what the thrower throws, 0 if nothing was thrown.
(module
  (import "thrower" "throw" (func $throw))
  (func (export "run") (result i32)
    (block $caught
      (try_table (catch_all $caught) (call $throw))
      (return (i32.const 0)))
    (i32.const 1)))
