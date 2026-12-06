;; One resource under two names: resource.new by the name it is exported
;; under, resource.rep by its definition. "run" returns the rep.
(component
  (type $r (resource (rep i32)))
  (export $re "r" (type $r))
  (core func $resource_new (canon resource.new $re))
  (core func $resource_rep (canon resource.rep $r))
  (core module $m
    (import "" "new" (func $new (param i32) (result i32)))
    (import "" "rep" (func $rep (param i32) (result i32)))
    (func (export "run") (result i32) (call $rep (call $new (i32.const 42)))))
  (core instance $i (instantiate $m
    (with "" (instance (export "new" (func $resource_new)) (export "rep" (func $resource_rep))))))
  (type $runt (func (result u32)))
  (canon lift (core func $i "run") (func $run (type $runt)))
  (export "run" (func $run))
)
