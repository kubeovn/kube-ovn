package daemon

import "testing"

func TestCNIExecutorConfigRemainsComparable(t *testing.T) {
	current := CNIExecutorConfig{EnableArpDetectIPConflict: true}
	other := CNIExecutorConfig{EnableArpDetectIPConflict: true}
	if current != other {
		t.Fatal("CNIExecutorConfig should remain comparable")
	}
	_ = NewCNIExecutor(current)
}
