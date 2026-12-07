;; An i64 shift of a zero-extended i32, stored to a value a loop carries, among enough other carried
;; values that the register allocator moves the shift's result between registers on the way back to
;; the loop's header. Reduced from unkernel's kw_run; TestAliasedExtend runs it against the interpreter.
(module
  (func (export "f") (param $n i32) (param $a i64) (param $b i32) (result i64)
    (local $i0 i32) (local $i1 i32) (local $i2 i32) (local $i3 i32) (local $i4 i32)
    (local $l0 i64) (local $l1 i64) (local $l2 i64) (local $l3 i64) (local $l4 i64)
    (local $l5 i64) (local $l6 i64) (local $l7 i64) (local $l8 i64) (local $l9 i64)
    (local $acc i64) (local $z i32) (local $z2 i32) (local $sum i64)
    (local.set $i1 (i32.add (local.get $b) (i32.const 1701057194)))
    (local.set $i4 (i32.add (local.get $b) (i32.const 386977620)))
    (local.set $l4 (i64.mul (local.get $a) (i64.const 2413937028588557327)))
    (block $out
      (loop $top
        (local.set $sum (i64.add (i64.rotl (local.get $sum) (i64.const 5))
          (i64.add (local.get $acc) (i64.extend_i32_u (i32.add (local.get $z) (local.get $z2))))))
        (local.set $n (i32.sub (local.get $n) (i32.const 1)))
        (if (i32.eqz (local.get $n)) (then (br $out)))
        (local.set $i3 (i32.add (local.get $i3) (local.get $i1)))
        (block
          (block
            (block
              (br_table 0 1 2 (i32.and (local.get $n) (i32.const 3))))
            (local.set $l3 (i64.add (local.get $l3) (local.get $l4))))
          ;; (i1 & 0xffff) << ((i4 >> 9) & 48): up to 48 bits past an i32.
          (local.set $acc (i64.shl
            (i64.extend_i32_u (i32.and (local.get $i1) (i32.const 0xffff)))
            (i64.extend_i32_u (i32.and (i32.shr_u (local.get $i4) (i32.const 9)) (i32.const 48))))))
        (local.set $l7 (i64.add (local.get $l7) (local.get $l7)))
        (local.set $l5 (i64.add (local.get $l5) (local.get $l4)))
        (local.set $l1 (i64.add (local.get $l1) (local.get $l2)))
        (local.set $l6 (i64.add (local.get $l6) (local.get $l6)))
        (local.set $l0 (i64.add (local.get $l0) (local.get $l9)))
        (br $top)))
    (i64.add (i64.add (i64.add (i64.add (i64.add
      (i64.add (i64.rotl
      (i64.add (i64.rotl
      (i64.add (i64.rotl
      (i64.add (i64.rotl
      (i64.add (i64.rotl
      (i64.add (i64.rotl
      (i64.add (i64.rotl
      (i64.add (i64.rotl
      (i64.add (i64.rotl
      (i64.add (i64.rotl (local.get $sum) (i64.const 7)) (local.get $l0))
        (i64.const 7)) (local.get $l1))
        (i64.const 7)) (local.get $l2))
        (i64.const 7)) (local.get $l3))
        (i64.const 7)) (local.get $l4))
        (i64.const 7)) (local.get $l5))
        (i64.const 7)) (local.get $l6))
        (i64.const 7)) (local.get $l7))
        (i64.const 7)) (local.get $l8))
        (i64.const 7)) (local.get $l9))
      (i64.extend_i32_u (local.get $i0))) (i64.extend_i32_u (local.get $i1)))
      (i64.extend_i32_u (local.get $i2))) (i64.extend_i32_u (local.get $i3)))
      (i64.extend_i32_u (local.get $i4)))))
