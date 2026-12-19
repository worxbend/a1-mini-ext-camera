module github.com/worxbend/a1-mini-ext-camera/apps/edge

go 1.26

require (
	github.com/coder/websocket v1.8.17
	github.com/eclipse/paho.mqtt.golang v1.5.2
	github.com/worxbend/a1-mini-ext-camera/pkg/protocol v0.0.0
	gopkg.in/yaml.v3 v3.0.1
)

require (
	github.com/gorilla/websocket v1.5.3 // indirect
	golang.org/x/net v0.55.0 // indirect
	golang.org/x/sync v0.19.0 // indirect
)

replace github.com/worxbend/a1-mini-ext-camera/pkg/protocol => ../../pkg/protocol
