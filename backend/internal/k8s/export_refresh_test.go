//go:build refreshprofile

package k8s

// ProfileInventoryClient exposes the real streaming client to external package tests only.
var ProfileInventoryClient = newInventoryClient
