package broker

// browserUnsafePorts matches the WHATWG/Chromium/Firefox/Safari restricted port list.
var browserUnsafePorts = map[int]bool{
	1719:  true, // H.323
	1720:  true, // H.323
	1723:  true, // PPTP
	2049:  true, // NFS
	3659:  true, // apple-sasl
	4045:  true, // lockd
	4190:  true, // ManageSieve
	5060:  true, // SIP
	5061:  true, // SIPS
	6566:  true, // SANE
	6697:  true, // IRC+TLS
	10080: true, // Amanda
}

// toolDefaultPorts contains well-known dev tool and infrastructure defaults inside 4100-4999.
var toolDefaultPorts = map[int]bool{
	4173: true, // Vite preview
	4190: true, // ManageSieve (also browser-unsafe)
	4200: true, // Angular CLI
	4222: true, // NATS
	4317: true, // OpenTelemetry gRPC
	4318: true, // OpenTelemetry HTTP
	4321: true, // Astro
	4444: true, // Selenium
	4566: true, // LocalStack
}

// IsDeniedPort reports whether port must never be allocated by Port Authority
// because it is browser-blocked or collides with a well-known tool default.
func IsDeniedPort(port int) bool {
	if browserUnsafePorts[port] || toolDefaultPorts[port] {
		return true
	}
	if port >= 6000 && port <= 6063 {
		return true // X11
	}
	if port >= 6665 && port <= 6669 {
		return true // IRC
	}
	return false
}
