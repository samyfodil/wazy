;; wait(how-long, cancel, until) calls wasi:clocks/monotonic-clock's
;; wait-for, or wait-until when until is set, lowered async. If the call does not return at once it cancels the subtask
;; when cancel is set, returning what subtask.cancel does, and otherwise
;; waits for it, returning the state its event reports. A call that returns
;; at once returns 100 plus its status.
(component
  (import "wasi:clocks/monotonic-clock@0.3.2" (instance $mc
    (export "wait-for" (func async (param "how-long" u64)))
    (export "wait-until" (func async (param "when" u64)))))
  (alias export $mc "wait-for" (func $wait-for))
  (alias export $mc "wait-until" (func $wait-until))

  (core module $libc (memory (export "mem") 1))
  (core instance $libc (instantiate $libc))
  (alias core export $libc "mem" (core memory $mem))

  (core func $wait (canon lower (func $wait-for) async))
  (core func $until (canon lower (func $wait-until) async))
  (core func $cancel (canon subtask.cancel))
  (core func $ws-new (canon waitable-set.new))
  (core func $join (canon waitable.join))
  (core func $ws-wait (canon waitable-set.wait (memory $mem)))

  (core module $m
    (import "c" "wait" (func $wait (param i64) (result i32)))
    (import "c" "until" (func $until (param i64) (result i32)))
    (import "c" "cancel" (func $cancel (param i32) (result i32)))
    (import "c" "ws-new" (func $ws-new (result i32)))
    (import "c" "join" (func $join (param i32 i32)))
    (import "c" "ws-wait" (func $ws-wait (param i32 i32) (result i32)))
    (import "libc" "mem" (memory 1))
    (func (export "wait") (param $d i64) (param $cancel i32) (param $u i32) (result i32)
      (local $r i32) (local $st i32) (local $ws i32)
      (local.set $r (if (result i32) (local.get $u)
        (then (call $until (local.get $d)))
        (else (call $wait (local.get $d)))))
      (if (i32.ne (i32.and (local.get $r) (i32.const 0xf)) (i32.const 1))
        (then (return (i32.add (i32.const 100) (local.get $r)))))
      (local.set $st (i32.shr_u (local.get $r) (i32.const 4)))
      (if (local.get $cancel) (then (return (call $cancel (local.get $st)))))
      (local.set $ws (call $ws-new))
      (call $join (local.get $st) (local.get $ws))
      (drop (call $ws-wait (local.get $ws) (i32.const 0)))
      (i32.load (i32.const 4))))

  (core instance $i (instantiate $m
    (with "c" (instance
      (export "wait" (func $wait))
      (export "until" (func $until))
      (export "cancel" (func $cancel))
      (export "ws-new" (func $ws-new))
      (export "join" (func $join))
      (export "ws-wait" (func $ws-wait))))
    (with "libc" (instance $libc))))

  (func (export "wait") (param "how-long" u64) (param "cancel" bool) (param "until" bool) (result u32)
    (canon lift (core func $i "wait")))
)
