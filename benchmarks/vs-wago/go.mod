module github.com/samyfodil/wazy/benchmarks/vs-wago

go 1.25.0

require (
	github.com/samyfodil/wazy v0.0.0-00010101000000-000000000000
	github.com/wago-org/wago v0.1.0-beta.17
)

require golang.org/x/sys v0.44.0 // indirect

replace github.com/samyfodil/wazy => ../..
