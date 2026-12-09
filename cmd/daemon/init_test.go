package main

import (
	"bytes"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"k8s.io/klog/v2"
)

func TestInitForOS(t *testing.T) {
	lookupErr := errors.New("lookup failed")
	turnOnErr := errors.New("turn on failed")
	turnOffErr := errors.New("turn off failed")
	tests := []struct {
		name           string
		setGeneveTxOff bool
		linkErr        error
		turnOnErr      error
		turnOffErr     error
		wantErr        error
		wantCalls      []string
		wantLog        string
	}{
		{name: "no geneve device with switch off", linkErr: netlink.LinkNotFoundError{}},
		{name: "no geneve device with switch on", setGeneveTxOff: true, linkErr: netlink.LinkNotFoundError{}},
		{name: "lookup failure with switch off only warns", linkErr: lookupErr, wantLog: lookupErr.Error()},
		{name: "lookup failure with switch on is returned", setGeneveTxOff: true, linkErr: lookupErr, wantErr: lookupErr, wantLog: lookupErr.Error()},
		{name: "switch off turns TX checksum on", wantCalls: []string{"on"}},
		{name: "turn on failure only warns", turnOnErr: turnOnErr, wantCalls: []string{"on"}, wantLog: turnOnErr.Error()},
		{name: "switch on turns TX checksum off", setGeneveTxOff: true, wantCalls: []string{"off"}},
		{name: "turn off failure is returned", setGeneveTxOff: true, turnOffErr: turnOffErr, wantErr: turnOffErr, wantCalls: []string{"off"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			originalLink, originalOn, originalOff := linkByName, turnOnNicTxChecksum, turnOffNicTxChecksum
			t.Cleanup(func() {
				linkByName, turnOnNicTxChecksum, turnOffNicTxChecksum = originalLink, originalOn, originalOff
			})
			var logs bytes.Buffer
			klog.LogToStderr(false)
			klog.SetOutput(&logs)
			t.Cleanup(func() { klog.SetOutput(os.Stderr); klog.LogToStderr(true) })

			var calls []string
			linkByName = func(string) (netlink.Link, error) { return nil, tt.linkErr }
			turnOnNicTxChecksum = func(string) error { calls = append(calls, "on"); return tt.turnOnErr }
			turnOffNicTxChecksum = func(string) error { calls = append(calls, "off"); return tt.turnOffErr }

			require.ErrorIs(t, initForOS(tt.setGeneveTxOff), tt.wantErr)
			require.Equal(t, tt.wantCalls, calls)
			if tt.wantLog == "" {
				require.Empty(t, logs.String())
			} else {
				require.Contains(t, logs.String(), tt.wantLog)
			}
		})
	}
}
