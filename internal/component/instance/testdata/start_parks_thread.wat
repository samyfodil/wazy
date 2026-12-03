;; A start function that creates a guest thread, lets it run until it
;; suspends, then traps. Instantiation fails with the thread still parked;
;; the failure path has to reap it before closing the core modules.
;;
;; Build: wasm-tools parse start_parks_thread.wat -o start_parks_thread.wasm
(component
 (core func $suspend (canon thread.suspend))
 (core func $switch (canon thread.yield-then-resume))
 (core module $table
  (import "" "suspend" (func $suspend (result i32)))
  (table (export "t") 1 funcref)
  (func $child (param i32) (drop (call $suspend)))
  (elem (i32.const 0) $child))
 (core instance $t (instantiate $table (with "" (instance (export "suspend" (func $suspend))))))
 (core type $ft (func (param i32)))
 (core func $new (canon thread.new-indirect $ft (table $t "t")))
 (core module $m
  (import "" "new" (func $new (param i32 i32) (result i32)))
  (import "" "switch" (func $switch (param i32) (result i32)))
  (func $start (drop (call $switch (call $new (i32.const 0) (i32.const 0)))) unreachable)
  (start $start))
 (core instance (instantiate $m (with "" (instance (export "new" (func $new)) (export "switch" (func $switch))))))
)
