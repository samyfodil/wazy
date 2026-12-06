;; issue #137's reproducer: future.new on a future whose element holds an own
;; below the top level.
(component
  (type $r (resource (rep i32)))
  (type $f (future (result (option (own $r)) (error u8))))
  (core func $future-new (canon future.new $f))
  (core module $m
    (import "" "future-new" (func $future-new (result i64)))
    (func (export "f") (drop (call $future-new))))
  (core instance $i (instantiate $m
    (with "" (instance (export "future-new" (func $future-new))))))
  (func (export "f") (canon lift (core func $i "f")))
)
