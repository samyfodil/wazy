;; future_nested_own.wat with a resource the host provides, as wasi:http 0.3's
;; trailers future holds an own<fields>: the guest gets its handle from the
;; host's "make" and writes it, nested, into a future the host reads. "drop"
;; drops the handle the guest wrote, to show it is gone.
(component
  (import "acme:api/host" (instance $host
    (export "fields" (type (sub resource)))
    (export "make" (func (result (own 0))))))
  (alias export $host "fields" (type $fields))
  (alias export $host "make" (func $make))
  (type $f (future (result (option (own $fields)) (error u8))))

  (core module $libc (memory (export "mem") 1))
  (core instance $libc (instantiate $libc))
  (alias core export $libc "mem" (core memory $mem))

  (core func $make_lowered (canon lower (func $make)))
  (core func $resource_drop (canon resource.drop $fields))
  (core func $future_new (canon future.new $f))
  (core func $future_write (canon future.write $f async (memory $mem)))

  (core module $m
    (import "canon" "make" (func $make (result i32)))
    (import "canon" "resource_drop" (func $resource_drop (param i32)))
    (import "canon" "future_new" (func $future_new (result i64)))
    (import "canon" "future_write" (func $future_write (param i32 i32) (result i32)))
    (import "libc" "mem" (memory 1))
    (global $h (mut i32) (i32.const 0))
    (func (export "run") (result i32)
      (local $packed i64)
      (global.set $h (call $make))
      (local.set $packed (call $future_new))
      (i32.store8 (i32.const 0) (i32.const 0))
      (i32.store8 (i32.const 4) (i32.const 1))
      (i32.store (i32.const 8) (global.get $h))
      (if (i32.ne (call $future_write (i32.wrap_i64 (i64.shr_u (local.get $packed) (i64.const 32))) (i32.const 0))
                  (i32.const -1))
        (then unreachable))
      (i32.wrap_i64 (local.get $packed)))
    (func (export "drop") (call $resource_drop (global.get $h))))

  (core instance $i (instantiate $m
    (with "canon" (instance
      (export "make" (func $make_lowered))
      (export "resource_drop" (func $resource_drop))
      (export "future_new" (func $future_new))
      (export "future_write" (func $future_write))))
    (with "libc" (instance $libc))))

  (type $runt (func (result $f)))
  (canon lift (core func $i "run") (func $run (type $runt)))
  (export "run" (func $run))
  (type $dropt (func))
  (canon lift (core func $i "drop") (func $drop (type $dropt)))
  (export "drop" (func $drop))
)
