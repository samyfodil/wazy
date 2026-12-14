;; Each export but id calls its host import n times (n > 0) and returns what
;; the calls folded into, so a runtime that skipped or garbled a call shows.
(module
  (import "env" "nop" (func $nop))
  (import "env" "add" (func $add (param i32 i32) (result i32)))
  (import "env" "add64" (func $add64 (param i64 i64) (result i64)))
  (import "env" "mix" (func $mix (param i64 f64 i32) (result i64)))
  (import "env" "wide" (func $wide (param i32 i32 i32 i32 i64 i64 i64 i64) (result i64)))
  ;; read sums the len bytes at ptr; write fills them with seed+i.
  (import "env" "read" (func $read (param i32 i32) (result i32)))
  (import "env" "write" (func $write (param i32 i32 i32)))
  (memory (export "memory") 1)

  (func (export "id") (param i32) (result i32) (local.get 0))

  (func (export "nop") (param $n i32) (result i32)
    (loop $l
      (call $nop)
      (br_if $l (local.tee $n (i32.sub (local.get $n) (i32.const 1)))))
    (i32.const 0))

  (func (export "add") (param $n i32) (result i32) (local $acc i32)
    (loop $l
      (local.set $acc (call $add (local.get $acc) (local.get $n)))
      (br_if $l (local.tee $n (i32.sub (local.get $n) (i32.const 1)))))
    (local.get $acc))

  (func (export "add64") (param $n i32) (result i64) (local $acc i64)
    (loop $l
      (local.set $acc (call $add64 (local.get $acc) (i64.extend_i32_u (local.get $n))))
      (br_if $l (local.tee $n (i32.sub (local.get $n) (i32.const 1)))))
    (local.get $acc))

  (func (export "mix") (param $n i32) (result i64) (local $acc i64)
    (loop $l
      (local.set $acc
        (call $mix (local.get $acc) (f64.convert_i32_s (local.get $n)) (local.get $n)))
      (br_if $l (local.tee $n (i32.sub (local.get $n) (i32.const 1)))))
    (local.get $acc))

  (func (export "wide") (param $n i32) (result i64) (local $acc i64)
    (loop $l
      (local.set $acc
        (call $wide (local.get $n) (local.get $n) (local.get $n) (local.get $n)
          (local.get $acc) (local.get $acc) (local.get $acc) (local.get $acc)))
      (br_if $l (local.tee $n (i32.sub (local.get $n) (i32.const 1)))))
    (local.get $acc))

  (func (export "read") (param $n i32) (result i32) (local $acc i32)
    (loop $l
      (local.set $acc (i32.add (local.get $acc)
        (call $read (i32.shl (i32.and (local.get $n) (i32.const 15)) (i32.const 6)) (i32.const 64))))
      (br_if $l (local.tee $n (i32.sub (local.get $n) (i32.const 1)))))
    (local.get $acc))

  (func (export "write") (param $n i32) (result i32)
    (loop $l
      (call $write (i32.shl (i32.and (local.get $n) (i32.const 15)) (i32.const 6)) (i32.const 64) (local.get $n))
      (br_if $l (local.tee $n (i32.sub (local.get $n) (i32.const 1)))))
    (i32.load (i32.const 0)))

  ;; A plugin's loop: the host hands it 64 bytes, it checksums them, then
  ;; reports the sum and has the host check the buffer: three host calls and a
  ;; little work of its own per iteration.
  (func (export "mixed") (param $n i32) (result i32) (local $acc i32) (local $i i32) (local $sum i32)
    (loop $l
      (call $write (i32.const 1024) (i32.const 64) (local.get $n))
      (local.set $sum (i32.const 0))
      (local.set $i (i32.const 0))
      (loop $c
        (local.set $sum (i32.add (i32.mul (local.get $sum) (i32.const 31))
          (i32.load8_u offset=1024 (local.get $i))))
        (br_if $c (i32.lt_u (local.tee $i (i32.add (local.get $i) (i32.const 1))) (i32.const 64))))
      (local.set $acc (call $add (local.get $acc) (local.get $sum)))
      (local.set $acc (i32.xor (local.get $acc) (call $read (i32.const 1024) (i32.const 64))))
      (br_if $l (local.tee $n (i32.sub (local.get $n) (i32.const 1)))))
    (local.get $acc))
)
