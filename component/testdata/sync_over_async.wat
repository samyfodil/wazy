;; Lowers an async-typed import without the async option, from a sync lift
;; and a callback lift: each call blocks until the host resolves it.
(component
  (type $ft (func async (result u32)))
  (import "get" (func $get (type $ft)))
  (core func $lowered (canon lower (func $get)))
  (core func $tr (canon task.return (result u32)))
  (core module $m
    (import "" "get" (func $get (result i32)))
    (import "" "tr" (func $tr (param i32)))
    (func (export "run") (result i32) call $get)
    (func (export "run-cb") (result i32) call $get call $tr i32.const 0)
    (func (export "cb") (param i32 i32 i32) (result i32) unreachable))
  (core instance $i (instantiate $m
    (with "" (instance (export "get" (func $lowered)) (export "tr" (func $tr))))))
  (func (export "run") (result u32) (canon lift (core func $i "run")))
  (func (export "run-async") (type $ft)
    (canon lift (core func $i "run-cb") async (callback (core func $i "cb")))))
