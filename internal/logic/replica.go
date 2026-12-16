package logic

import (
	"crypto/rand"
	"encoding/hex"
	"os"
)

// NewReplicaID returns an identity to share across this replica's leases and job claims.
func NewReplicaID() string {
	host, _ := os.Hostname()
	var b [4]byte
	_, _ = rand.Read(b[:])
	return host + "-" + hex.EncodeToString(b[:])
}
