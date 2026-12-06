;; A guest writes a future<result<option<own<r>>, u8>> -- wasi:http 0.3's
;; trailers shape -- and returns its readable end, which the host reads. The
;; guest's future.write is pending when "run" returns, so the host's read
;; rendezvouses with it and moves the own<r> nested in the value out of the
;; guest's table. "rep" is resource.rep of the handle the guest wrote, to show
;; it is gone.
(component
  (type $r (resource (rep i32)))
  (export $re "r" (type $r))
  (type $f (future (result (option (own $re)) (error u8))))

  (core module $libc (memory (export "mem") 1))
  (core instance $libc (instantiate $libc))
  (alias core export $libc "mem" (core memory $mem))

  (core func $resource_new (canon resource.new $r))
  (core func $resource_rep (canon resource.rep $r))
  (core func $future_new (canon future.new $f))
  (core func $future_write (canon future.write $f async (memory $mem)))

  (core module $m
    (import "canon" "resource_new" (func $resource_new (param i32) (result i32)))
    (import "canon" "resource_rep" (func $resource_rep (param i32) (result i32)))
    (import "canon" "future_new" (func $future_new (result i64)))
    (import "canon" "future_write" (func $future_write (param i32 i32) (result i32)))
    (import "libc" "mem" (memory 1))
    (global $h (mut i32) (i32.const 0))
    (func (export "run") (result i32)
      (local $packed i64)
      (global.set $h (call $resource_new (i32.const 42)))
      (local.set $packed (call $future_new))
      ;; ok(some(h)): the result's case at 0, the option's at 4, the handle at 8
      (i32.store8 (i32.const 0) (i32.const 0))
      (i32.store8 (i32.const 4) (i32.const 1))
      (i32.store (i32.const 8) (global.get $h))
      (if (i32.ne (call $future_write (i32.wrap_i64 (i64.shr_u (local.get $packed) (i64.const 32))) (i32.const 0))
                  (i32.const -1))
        (then unreachable))
      (i32.wrap_i64 (local.get $packed)))
    (func (export "rep") (result i32) (call $resource_rep (global.get $h))))

  (core instance $i (instantiate $m
    (with "canon" (instance
      (export "resource_new" (func $resource_new))
      (export "resource_rep" (func $resource_rep))
      (export "future_new" (func $future_new))
      (export "future_write" (func $future_write))))
    (with "libc" (instance $libc))))

  (type $runt (func (result $f)))
  (canon lift (core func $i "run") (func $run (type $runt)))
  (export "run" (func $run))
  (type $rept (func (result u32)))
  (canon lift (core func $i "rep") (func $rep (type $rept)))
  (export "rep" (func $rep))
)
