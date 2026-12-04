package util

import "golang.org/x/exp/collection/set"

type NamedPortInfo struct {
	PortID   int32
	Protocol string
	Pods     set.Set[string]
}
