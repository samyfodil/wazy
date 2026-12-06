;; A future<result<option<own<fields>>, u8>> of a host resource crossing a
;; host import each way, as wasi:http 0.3's trailers do: "run" passes the
;; readable end of one the guest writes to the host's "sink", and "take" reads
;; one the host created and drops the handle it carries.
(component
  (import "acme:api/host" (instance $host
    (export "fields" (type (sub resource)))
    (export "make" (func (result (own 0))))
    (type $f (future (result (option (own 0)) (error u8))))
    (export "sink" (func (param "f" $f)))))
  (alias export $host "fields" (type $fields))
  (alias export $host "make" (func $make))
  (alias export $host "sink" (func $sink))
  (type $f (future (result (option (own $fields)) (error u8))))

  (core module $libc (memory (export "mem") 1))
  (core instance $libc (instantiate $libc))
  (alias core export $libc "mem" (core memory $mem))

  (core func $make_lowered (canon lower (func $make)))
  (core func $sink_lowered (canon lower (func $sink)))
  (core func $resource_drop (canon resource.drop $fields))
  (core func $future_new (canon future.new $f))
  (core func $future_write (canon future.write $f (memory $mem)))
  (core func $future_read (canon future.read $f (memory $mem)))

  (core module $m
    (import "canon" "make" (func $make (result i32)))
    (import "canon" "sink" (func $sink (param i32)))
    (import "canon" "resource_drop" (func $resource_drop (param i32)))
    (import "canon" "future_new" (func $future_new (result i64)))
    (import "canon" "future_write" (func $future_write (param i32 i32) (result i32)))
    (import "canon" "future_read" (func $future_read (param i32 i32) (result i32)))
    (import "libc" "mem" (memory 1))
    (func (export "run") (result i32)
      (local $packed i64)
      (local.set $packed (call $future_new))
      (call $sink (i32.wrap_i64 (local.get $packed)))
      (i32.store8 (i32.const 0) (i32.const 0))
      (i32.store8 (i32.const 4) (i32.const 1))
      (i32.store (i32.const 8) (call $make))
      (call $future_write (i32.wrap_i64 (i64.shr_u (local.get $packed) (i64.const 32))) (i32.const 0)))
    (func (export "take") (param $f i32) (result i32)
      (drop (call $future_read (local.get $f) (i32.const 16)))
      (call $resource_drop (i32.load (i32.const 24)))
      (i32.load8_u (i32.const 20))))

  (core instance $i (instantiate $m
    (with "canon" (instance
      (export "make" (func $make_lowered))
      (export "sink" (func $sink_lowered))
      (export "resource_drop" (func $resource_drop))
      (export "future_new" (func $future_new))
      (export "future_write" (func $future_write))
      (export "future_read" (func $future_read))))
    (with "libc" (instance $libc))))

  (type $runt (func (result u32)))
  (canon lift (core func $i "run") (func $run (type $runt)))
  (export "run" (func $run))
  (type $taket (func (param "f" $f) (result u32)))
  (canon lift (core func $i "take") (memory $mem) (func $take (type $taket)))
  (export "take" (func $take))
)
