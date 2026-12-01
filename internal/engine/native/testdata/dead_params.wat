(module
  ;; $x goes around the loop and nothing reads it, so it is no longer a loop parameter.
  (func (export "dead") (param i32) (result i32)
    (local $x i64)
    (loop $l
      local.get $x
      drop
      i64.const 0xffff8bcaee88
      local.set $x
      local.get 0
      i32.const 1
      i32.sub
      local.tee 0
      br_if $l)
    local.get 0)
  ;; The same loop, but its exit reads $x.
  (func (export "live") (param i32) (result i64)
    (local $x i64)
    (loop $l
      local.get $x
      i64.const 3
      i64.add
      local.set $x
      local.get 0
      i32.const 1
      i32.sub
      local.tee 0
      br_if $l)
    local.get $x))
