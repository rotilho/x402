// Package atto implements the native transaction profile for x402 exact payments.
package atto

const (
	SchemeExact = "exact"
	CAIPFamily  = "atto:*"
	Asset       = "atto"
	Decimals    = 9
	Native      = "native"

	NetworkLive  = "atto:live"
	NetworkBeta  = "atto:beta"
	NetworkDev   = "atto:dev"
	NetworkLocal = "atto:local"

	MaxAmount   = 18_000_000_000_000_000_000
	MaxFutureMS = 60_000
)

type networkParameters struct {
	native    string
	blockByte byte
	factor    uint64
}

var networks = map[string]networkParameters{
	NetworkLive:  {"LIVE", 0, 1},
	NetworkBeta:  {"BETA", 1, 10},
	NetworkDev:   {"DEV", 2, 100},
	NetworkLocal: {"LOCAL", 3, 100_000},
}

// NativeNetwork returns the Atto name for a supported CAIP-2 network, or "".
func NativeNetwork(network string) string {
	return networks[network].native
}
