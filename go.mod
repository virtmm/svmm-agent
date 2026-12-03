module github.com/virtmm/svmm-agent

go 1.26.0

require (
	github.com/virtmm/svmm-proto v0.0.0
	go.uber.org/zap v1.28.0
	google.golang.org/grpc v1.85.0
	google.golang.org/protobuf v1.36.12
	libvirt.org/go/libvirt v1.12009.0
	libvirt.org/go/libvirtxml v1.12008.0
)

require (
	github.com/google/uuid v1.6.0 // indirect
	go.uber.org/multierr v1.10.0 // indirect
	golang.org/x/net v0.60.0 // indirect
	golang.org/x/sys v0.48.0 // indirect
	golang.org/x/text v0.42.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260817212433-ac3dfec99bb1 // indirect
)

// Local development only. Remove this line once svmm-proto is published and
// pin a release tag: go get github.com/virtmm/svmm-proto@v0.1.0
replace github.com/virtmm/svmm-proto => ../svmm-proto
