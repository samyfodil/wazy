;; Functions for TestTableSetFunction to put in table_set_function.wat's tables.
(module
  (func (export "mul") (param i32 i32) (result i32) (i32.mul (local.get 0) (local.get 1)))
  (func (export "neg") (param i32) (result i32) (i32.sub (i32.const 0) (local.get 0))))
