;; Ands and ors of comparisons, which the arm64 backend chains with conditional compares, run against the
;; interpreter by TestCmpChain.
(module
  (memory 1)
  ;; Nine compares with one threshold, anded: the value of fast-corners' test.
  (func (export "all9") (param $a i32) (param $b i32) (param $c i32) (param $d i32) (param $e i32)
    (param $f i32) (param $g i32) (param $h i32) (param $t i32) (result i32)
    (i32.and (i32.and (i32.and (i32.and (i32.and (i32.and (i32.and (i32.and
      (i32.gt_s (local.get $a) (local.get $t)) (i32.gt_s (local.get $b) (local.get $t)))
      (i32.gt_s (local.get $c) (local.get $t))) (i32.gt_s (local.get $d) (local.get $t)))
      (i32.gt_s (local.get $e) (local.get $t))) (i32.gt_s (local.get $f) (local.get $t)))
      (i32.gt_s (local.get $g) (local.get $t))) (i32.gt_s (local.get $h) (local.get $t)))
      (i32.lt_u (local.get $a) (i32.const 1000))))

  ;; Two such chains, one of greater and one of less, ored with what came before.
  (func (export "either") (param $acc i32) (param $a i32) (param $b i32) (param $c i32) (param $lo i32) (param $hi i32) (result i32)
    (i32.or (i32.or (local.get $acc)
      (i32.and (i32.and (i32.gt_s (local.get $a) (local.get $hi)) (i32.gt_s (local.get $b) (local.get $hi))) (i32.gt_s (local.get $c) (local.get $hi))))
      (i32.and (i32.and (i32.lt_s (local.get $a) (local.get $lo)) (i32.lt_s (local.get $b) (local.get $lo))) (i32.lt_s (local.get $c) (local.get $lo)))))

  ;; Ands and ors mixed, i64 and i32 compares, constants an immediate takes and one it does not.
  (func (export "mixed") (param $a i64) (param $b i64) (param $c i64) (param $x i32) (param $y i32) (result i32)
    (i32.or
      (i32.and (i32.and
        (i32.or (i64.lt_u (local.get $a) (local.get $b)) (i64.eq (local.get $c) (i64.const 31)))
        (i32.ge_s (local.get $x) (i32.const 7)))
        (i32.ne (local.get $y) (i32.const 100)))
      (i64.gt_s (local.get $c) (i64.const -5))))

  ;; The compare first, the chain second.
  (func (export "leftleaf") (param $x i32) (param $y i32) (param $z i32) (result i32)
    (i32.and (i32.eq (local.get $x) (i32.const 1))
      (i32.or (i32.eq (local.get $y) (i32.const 2)) (i32.le_u (local.get $z) (i32.const 40000)))))

  ;; A chain whose middle has another use: only what is used once joins it.
  (func (export "shared") (param $a i32) (param $b i32) (param $c i32) (result i32)
    (local $m i32)
    (local.set $m (i32.and (i32.lt_s (local.get $a) (local.get $b)) (i32.gt_u (local.get $b) (local.get $c))))
    (i32.add (i32.or (local.get $m) (i32.eq (local.get $a) (local.get $c))) (i32.mul (local.get $m) (i32.const 10))))

  ;; A chain deciding a select.
  (func (export "pick") (param $a i64) (param $b i64) (param $c i64) (result i64)
    (select (local.get $a) (local.get $c)
      (i32.and (i32.and (i64.lt_s (local.get $a) (local.get $b)) (i64.gt_u (local.get $c) (local.get $b))) (i64.ne (local.get $a) (local.get $c)))))

  ;; A chain deciding a branch, both ways round.
  (func (export "branch") (param $a i32) (param $b i32) (param $c i32) (param $d i32) (result i32)
    (if (result i32) (i32.or (i32.or (i32.lt_u (local.get $a) (local.get $b)) (i32.lt_u (local.get $c) (local.get $d))) (i32.eq (local.get $a) (local.get $d)))
      (then (if (result i32) (i32.eqz (i32.and (i32.and (i32.ge_s (local.get $a) (local.get $c)) (i32.ne (local.get $b) (i32.const 0))) (i32.gt_s (local.get $d) (i32.const -40000))))
        (then (i32.const 1)) (else (i32.const 2))))
      (else (i32.const 3))))
  ;; Compares of loaded values, each load checked against the bounds between them, a store in the middle
  ;; that the next load reads back: the values are used again after, as fast-corners' are.
  (func (export "loaded") (param $p i32) (param $t i32) (param $x i32) (result i32)
    (local $a i32) (local $b i32) (local $c i32)
    (i32.add
      (i32.and
        (i32.and
          (i32.gt_s (local.tee $a (i32.load (local.get $p))) (local.get $t))
          (block (result i32)
            (i32.store offset=4 (local.get $p) (local.get $x))
            (i32.lt_u (local.tee $b (i32.load offset=4 (local.get $p))) (local.get $t))))
        (i32.ne (local.tee $c (i32.load offset=8 (local.get $p))) (local.get $t)))
      (i32.mul (i32.add (i32.add (local.get $a) (local.get $b)) (local.get $c)) (i32.const 2))))
)
