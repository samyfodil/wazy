(module
  (type $snap (func (param i32 i32) (result i32)))
  (import "example" "snap" (func $snap (type $snap)))
  (import "example" "snapnow" (func $snapnow (type $snap)))
  (import "example" "restore" (func $restore (param i32)))
  (table 1 funcref)
  (elem (i32.const 0) $snapnow)
  (elem declare func $snapnow)
  (global $n (mut i32) (i32.const 0))

  ;; Restores the same snapshot twice, from a frame it called, into a host call with more params than results.
  (func (export "twice") (result i32) (local i32)
    (local.set 0 (i32.add (i32.const 1000) (call $snap (i32.const 7) (i32.const 8))))
    (global.set $n (i32.add (global.get $n) (i32.const 1)))
    (if (i32.lt_u (global.get $n) (i32.const 3))
      (then (call $restore (local.get 0))))
    (i32.add (local.get 0) (i32.mul (global.get $n) (i32.const 100))))

  ;; Tail calls into a host function run as plain calls: a restore returns from the frame.
  (func $tail_indirect (result i32)
    (return_call_indirect (type $snap) (i32.const 7) (i32.const 8) (i32.const 0)))
  (func $tail_ref (result i32)
    (return_call_ref $snap (i32.const 7) (i32.const 8) (ref.func $snapnow)))
  (func (export "tail_indirect") (result i32)
    (i32.add (i32.const 1000) (call $tail_indirect)))
  (func (export "tail_ref") (result i32)
    (i32.add (i32.const 1000) (call $tail_ref)))
)
