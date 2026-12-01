//go:build go1.24

package restapi

import "crypto/tls"

func addHybridTLSGroup(groups map[string]tls.CurveID) {
	groups["X25519MLKEM768"] = tls.X25519MLKEM768
}
