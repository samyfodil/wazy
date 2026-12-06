;; sync_over_async.wat's sync lift alone: an instance that binds no async
;; canon, so the call has no task and blocks by driving the scheduler.
(component
  (type $ft (func async (result u32)))
  (import "get" (func $get (type $ft)))
  (core func $lowered (canon lower (func $get)))
  (core module $m
    (import "" "get" (func $get (result i32)))
    (func (export "run") (result i32) call $get))
  (core instance $i (instantiate $m (with "" (instance (export "get" (func $lowered))))))
  (func (export "run") (result u32) (canon lift (core func $i "run"))))
