;; Throws, so that a catch elsewhere has to unwind the frames between.
(module
  (tag $e)
  (func (export "throw") (throw $e)))
