;; Segment 0 is active, so instantiation copies and drops it: only a
;; zero-length memory.init may name it afterwards. Segment 1 is passive.
(module
  (memory 1)
  (data (i32.const 0) "\37")
  (data "\42")
  (func (export "init") (param $seg i32) (param $n i32) (result i32)
    (if (local.get $seg)
      (then (memory.init 1 (i32.const 8) (i32.const 0) (local.get $n)))
      (else (memory.init 0 (i32.const 8) (i32.const 0) (local.get $n))))
    (i32.load8_u (i32.const 8))))
