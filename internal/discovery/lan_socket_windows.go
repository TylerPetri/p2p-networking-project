package discovery

import "net"

const lanSupported = false

func lanListenConfig() net.ListenConfig { return net.ListenConfig{} }
