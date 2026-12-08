// Its own module so golang.org/x/term, which puts the terminal in raw mode for the guest's console,
// stays out of wazy's.
module github.com/samyfodil/wazy/examples/unkernel

go 1.25.0

require (
	github.com/samyfodil/wazy v0.0.0
	golang.org/x/term v0.43.0
)

require golang.org/x/sys v0.44.0 // indirect

replace github.com/samyfodil/wazy => ../..
