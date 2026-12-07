;; Awaits an async-lowered import whose list result the host resolves at
;; once or after the call returned, and calls a sync-lowered one: each result
;; is stored through a realloc that traps unless it runs with a context of
;; its own, as the Canonical ABI runs every realloc.
(component
  (type $ft (func async (result (list u8))))
  (import "get" (func $get (type $ft)))
  (type $sft (func (result (list u8))))
  (import "get-sync" (func $getsync (type $sft)))
  (core func $ctxget (canon context.get i32 0))
  (core module $libc
    (import "" "ctxget" (func $ctxget (result i32)))
    (memory (export "mem") 1)
    ;; A realloc is a task of its own: it finds its context slot empty,
    ;; whatever its caller's holds.
    (func (export "realloc") (param i32 i32 i32 i32) (result i32)
      (if (call $ctxget) (then unreachable))
      (i32.const 1024)))
  (core instance $libc (instantiate $libc (with "" (instance (export "ctxget" (func $ctxget))))))
  (alias core export $libc "mem" (core memory $mem))
  (alias core export $libc "realloc" (core func $realloc))
  (core func $lowered (canon lower (func $get) async (memory $mem) (realloc $realloc)))
  (core func $loweredsync (canon lower (func $getsync) (memory $mem) (realloc $realloc)))
  (core func $ctxset (canon context.set i32 0))
  (core func $wsnew (canon waitable-set.new))
  (core func $join (canon waitable.join))
  (core func $drop (canon subtask.drop))
  (core func $tr (canon task.return (result (list u8)) (memory $mem)))
  (core module $m
    (import "" "mem" (memory 1))
    (import "" "get" (func $get (param i32) (result i32)))
    (import "" "ctxset" (func $ctxset (param i32)))
    (import "" "wsnew" (func $wsnew (result i32)))
    (import "" "join" (func $join (param i32 i32)))
    (import "" "drop" (func $drop (param i32)))
    (import "" "tr" (func $tr (param i32 i32)))
    (import "" "getsync" (func $getsync (param i32)))
    (func (export "run-sync") (result i32)
      (call $ctxset (i32.const 1024))
      (call $getsync (i32.const 16))
      (call $tr (i32.load (i32.const 16)) (i32.load (i32.const 20)))
      (i32.const 0))
    (func (export "run") (result i32)
      (local $ws i32) (local $status i32)
      (call $ctxset (i32.const 1024))
      (local.set $status (call $get (i32.const 16)))
      ;; RETURNED: the result is already at 16.
      (if (i32.eq (local.get $status) (i32.const 2))
        (then
          (call $tr (i32.load (i32.const 16)) (i32.load (i32.const 20)))
          (return (i32.const 0))))
      (local.set $ws (call $wsnew))
      ;; STARTED, with the subtask's handle above the low 4 bits.
      (call $join (i32.shr_u (local.get $status) (i32.const 4)) (local.get $ws))
      ;; WAIT on the set.
      (i32.or (i32.const 2) (i32.shl (local.get $ws) (i32.const 4))))
    (func (export "cb") (param $event i32) (param $handle i32) (param $state i32) (result i32)
      (call $drop (local.get $handle))
      (call $tr (i32.load (i32.const 16)) (i32.load (i32.const 20)))
      (i32.const 0)))
  (core instance $i (instantiate $m (with "" (instance
    (export "mem" (memory $mem)) (export "get" (func $lowered)) (export "ctxset" (func $ctxset))
    (export "wsnew" (func $wsnew)) (export "join" (func $join)) (export "drop" (func $drop))
    (export "tr" (func $tr)) (export "getsync" (func $loweredsync))))))
  (func (export "run-async") (type $ft)
    (canon lift (core func $i "run") async (memory $mem) (callback (core func $i "cb"))))
  (func (export "run-sync") (type $ft)
    (canon lift (core func $i "run-sync") async (memory $mem) (callback (core func $i "cb")))))
