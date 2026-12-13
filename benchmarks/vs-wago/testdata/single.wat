;; A guest whose only import is one typed scalar function: wago gives a
;; PreparedSession on such a module a host-call lane of its own.
(module
  (import "env" "add" (func $add (param i32 i32) (result i32)))
  (func (export "add") (param $n i32) (result i32) (local $acc i32)
    (loop $l
      (local.set $acc (call $add (local.get $acc) (local.get $n)))
      (br_if $l (local.tee $n (i32.sub (local.get $n) (i32.const 1)))))
    (local.get $acc)))
