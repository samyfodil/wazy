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
)
