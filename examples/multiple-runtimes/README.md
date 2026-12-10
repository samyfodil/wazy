## Multiple runtimes

This example creates two `wazy.Runtime` instances that share a compilation
cache. Each runtime instantiates its own stateful `env` host module, so each
counter starts at zero even when the runtimes reuse compiled code.

Close both runtimes before closing the shared cache. The caller owns the cache
and can reuse it for other runtimes until it is closed.

```bash
$ go run counter.go
m1 counter=0
m2 counter=0
m1 counter=1
m2 counter=1
```
