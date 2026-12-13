package logic

import (
	"crypto/rand"
	"encoding/hex"
	"os"
)

// ReplicaID names this process in leases and job claims other replicas see.
var ReplicaID = func() string {
	host, _ := os.Hostname()
	var b [4]byte
	_, _ = rand.Read(b[:])
	return host + "-" + hex.EncodeToString(b[:])
}()
