//go:build !go1.24

package restapi

import "crypto/tls"

func addHybridTLSGroup(map[string]tls.CurveID) {}
