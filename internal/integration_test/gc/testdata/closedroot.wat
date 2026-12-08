(module
  (import "host" "block" (func $block))
  (import "host" "report" (func $report (param i32)))
  (type $s (struct (field i32)))
  (global $g (mut (ref null $s)) (ref.null $s))

  ;; Keeps a struct holding n in the global, and nowhere else once it returns.
  (func (export "keep") (param $n i32)
    (global.set $g (struct.new $s (local.get $n))))

  ;; Blocks in the host, then reports what the kept struct holds: the module may close, and a collection
  ;; run, while it is blocked.
  (func (export "block_report")
    (call $block)
    (call $report (struct.get $s 0 (global.get $g))))

  ;; Allocates n structs and drops them, enough to ask for a collection.
  (func (export "churn") (param $n i32)
    (local $i i32)
    (loop $l
      (drop (struct.new $s (local.get $i)))
      (local.set $i (i32.add (local.get $i) (i32.const 1)))
      (br_if $l (i32.lt_u (local.get $i) (local.get $n)))))
)
