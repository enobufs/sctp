module github.com/pion/sctp/bench

go 1.26.0

require (
	github.com/pion/logging v0.2.4
	github.com/pion/sctp v0.0.0
	github.com/quic-go/quic-go v0.66.0
	golang.org/x/sys v0.50.0
)

require (
	github.com/pion/randutil v0.1.0 // indirect
	github.com/pion/transport/v5 v5.1.6 // indirect
	golang.org/x/crypto v0.54.0 // indirect
	golang.org/x/net v0.56.0 // indirect
)

replace github.com/pion/sctp => ../
