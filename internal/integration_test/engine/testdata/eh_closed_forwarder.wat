;; A frame between the throw and the catch, in a module that closes before the throw.
(module
  (import "thrower" "throw" (func $throw))
  (func (export "forward") (call $throw)))
