module github.com/worxbend/a1-mini-ext-camera/apps/backend

go 1.26.0

require (
	github.com/coder/websocket v1.8.17
	github.com/google/uuid v1.6.0
	github.com/klauspost/compress v1.21.0
	github.com/oracle/oci-go-sdk/v65 v65.134.0
	github.com/worxbend/a1-mini-ext-camera/pkg/protocol v0.0.0
	golang.org/x/crypto v0.62.0
	modernc.org/sqlite v1.64.0
)

require (
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/gofrs/flock v0.10.0 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/ncruces/go-strftime v1.1.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	github.com/sony/gobreaker/v2 v2.4.0 // indirect
	github.com/youmark/pkcs8 v0.0.0-20240726163527-a2c0da244d78 // indirect
	golang.org/x/sys v0.51.0 // indirect
	modernc.org/libc v1.80.1 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.12.1 // indirect
)

replace github.com/worxbend/a1-mini-ext-camera/pkg/protocol => ../../pkg/protocol
