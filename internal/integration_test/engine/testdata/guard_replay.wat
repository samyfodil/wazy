(module
  (memory 1 2)
  (global $g i32 (i32.const 620756992))
  (global $m (export "m") (mut i32) (i32.const 0))
  ;; The first load is out of bounds. The second check takes what it loads,
  ;; and the third widens the first's across the store to $m.
  (func (export "f")
    (drop (i32.load (i32.load offset=8 (global.get $g))))
    (global.set $m (global.get $g))
    (drop (i32.load offset=16 (global.get $g)))))
