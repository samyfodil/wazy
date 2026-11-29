(module
  (memory 1)
  ;; One long loop, in an if and a block, over params and locals of every type, and memory.
  (func (export "single") (param $n i32) (param $p i64) (param $f f64) (result f64)
    (local $i i32) (local $acc i64) (local $x f32) (local $y f64)
    (local.set $x (f32.const 1.5))
    (if (i32.gt_s (local.get $n) (i32.const 0))
      (then
        (block $done
          (loop $l
            (br_if $done (i32.ge_u (local.get $i) (local.get $n)))
            (local.set $acc (i64.add (local.get $acc)
              (i64.add (i64.extend_i32_u (i32.mul (local.get $i) (i32.const 3))) (local.get $p))))
            (local.set $x (f32.add (local.get $x) (f32.const 0.25)))
            (local.set $y (f64.add (local.get $y)
              (f64.mul (local.get $f) (f64.convert_i32_u (i32.and (local.get $i) (i32.const 7))))))
            (i32.store (i32.and (i32.mul (local.get $i) (i32.const 4)) (i32.const 0xfffc)) (local.get $i))
            (local.set $i (i32.add (local.get $i) (i32.const 1)))
            (br $l)))))
    (f64.add
      (f64.add (f64.convert_i64_s (local.get $acc)) (local.get $y))
      (f64.add (f64.promote_f32 (local.get $x)) (f64.convert_i32_u (i32.load (i32.const 40))))))
  ;; Nested loops: the inner one runs long.
  (func (export "nested") (param $n i32) (result i64)
    (local $i i32) (local $j i32) (local $s i64)
    (loop $outer
      (local.set $j (i32.const 0))
      (loop $inner
        (local.set $s (i64.add (local.get $s) (i64.extend_i32_u (i32.xor (local.get $i) (local.get $j)))))
        (local.set $j (i32.add (local.get $j) (i32.const 1)))
        (br_if $inner (i32.lt_u (local.get $j) (local.get $n))))
      (local.set $i (i32.add (local.get $i) (i32.const 1)))
      (br_if $outer (i32.lt_u (local.get $i) (i32.const 3))))
    (local.get $s))
  ;; A loop with a value under it on the stack, which cannot move.
  (func (export "under") (param $n i32) (result i32)
    (local $i i32)
    (i32.add (i32.const 5)
      (loop $l (result i32)
        (local.set $i (i32.add (local.get $i) (i32.const 1)))
        (br_if $l (i32.lt_u (local.get $i) (local.get $n)))
        (local.get $i))))
;; A small loop with no counter, which the optimizer unrolls, in one that calls it often: the inner
  ;; one runs out of budget, so the OSR entry starts in an unrolled loop.
  (func (export "unrolled") (param $n i32) (result i64)
    (local $i i32) (local $x i32) (local $s i64)
    (loop $outer
      (local.set $x (i32.or (i32.mul (local.get $i) (i32.const -1640531535)) (i32.const 1)))
      (loop $inner
        (local.set $s (i64.add (local.get $s) (i64.extend_i32_u (local.get $x))))
        (br_if $inner (local.tee $x (i32.shr_u (local.get $x) (i32.const 1)))))
      (local.set $i (i32.add (local.get $i) (i32.const 1)))
      (br_if $outer (i32.lt_u (local.get $i) (local.get $n))))
    (local.get $s))
  ;; A popcount loop, which the optimizer lowers as no loop, ahead of the long one: it still counts, so
  ;; the long one keeps the number the one-pass code gave it.
  (func (export "afterpop") (param $n i32) (result i64)
    (local $i i32) (local $x i32) (local $c i32) (local $s i64)
    (local.set $x (local.get $n))
    (loop $pop
      (local.set $c (i32.add (local.get $c) (i32.const 1)))
      (local.set $x (i32.and (local.get $x) (i32.add (local.get $x) (i32.const -1))))
      (br_if $pop (local.get $x)))
    (loop $l
      (local.set $s (i64.add (local.get $s) (i64.extend_i32_u (i32.mul (local.get $i) (local.get $c)))))
      (local.set $i (i32.add (local.get $i) (i32.const 1)))
      (br_if $l (i32.lt_u (local.get $i) (local.get $n))))
    (local.get $s))
  ;; A map over memory, which the optimizer turns into vector code, run again and again: the OSR entry
  ;; starts in its scalar loop, and the rounds after go through the vector one.
  (func (export "vecmap") (param $n i32) (result i32)
    (local $i i32) (local $r i32) (local $sum i32)
    (loop $rep
      (local.set $i (i32.const 0))
      (loop $map
        (i32.store offset=8192 (i32.shl (local.get $i) (i32.const 2))
          (i32.add (i32.mul (i32.load offset=8192 (i32.shl (local.get $i) (i32.const 2))) (i32.const 3)) (i32.const 1)))
        (local.set $i (i32.add (local.get $i) (i32.const 1)))
        (br_if $map (i32.lt_u (local.get $i) (i32.const 1000))))
      (local.set $r (i32.add (local.get $r) (i32.const 1)))
      (br_if $rep (i32.lt_u (local.get $r) (local.get $n))))
    (local.set $i (i32.const 0))
    (loop $s
      (local.set $sum (i32.add (local.get $sum) (i32.load offset=8192 (i32.shl (local.get $i) (i32.const 2)))))
      (local.set $i (i32.add (local.get $i) (i32.const 1)))
      (br_if $s (i32.lt_u (local.get $i) (i32.const 1000))))
    (local.get $sum))
)
