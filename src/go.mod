module github.com/angelnu/vyos-dashboard

go 1.26.0

toolchain go1.26.3

require github.com/foltik/vyos-client-go v0.5.0

require (
	github.com/go-resty/resty/v2 v2.6.0 // indirect
	golang.org/x/net v0.55.0 // indirect
)

replace github.com/foltik/vyos-client-go => github.com/angelnu/vyos-client-go v0.5.0
