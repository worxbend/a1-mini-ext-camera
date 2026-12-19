module github.com/worxbend/a1-mini-ext-camera/apps/edge

go 1.26

require (
	github.com/worxbend/a1-mini-ext-camera/pkg/protocol v0.0.0
	gopkg.in/yaml.v3 v3.0.1
)

replace github.com/worxbend/a1-mini-ext-camera/pkg/protocol => ../../pkg/protocol
