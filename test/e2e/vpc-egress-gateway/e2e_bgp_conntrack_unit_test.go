package multus

import "testing"

func TestHasSharedSNATEntry(t *testing.T) {
	const vip = "fc00:f853:ccd:e793:1234:5678:9abc:def0"
	const destination = "fc00:f853:ccd:e793::5"
	tests := []struct {
		name string
		out  string
		want bool
	}{
		{
			name: "translated reply tuple",
			out:  "tcp 6 120 ESTABLISHED src=fd00:10::2 dst=" + destination + " sport=1 dport=8080 src=" + destination + " dst=" + vip + " sport=8080 dport=1 [ASSURED]",
			want: true,
		},
		{
			name: "translated original tuple",
			out:  "tcp 6 120 ESTABLISHED src=" + vip + " dst=" + destination + " sport=1 dport=8080 src=" + destination + " dst=fd00:10::2 sport=8080 dport=1 [ASSURED]",
			want: true,
		},
		{
			name: "VIP on another flow",
			out: "tcp 6 120 ESTABLISHED src=fd00:10::2 dst=" + destination + " sport=1 dport=8080\n" +
				"tcp 6 120 ESTABLISHED src=" + vip + " dst=192.0.2.1 sport=2 dport=80",
			want: false,
		},
		{
			name: "destination without VIP",
			out:  "tcp 6 120 ESTABLISHED src=fd00:10::2 dst=" + destination + " sport=1 dport=8080 src=" + destination + " dst=fd00:10::2 sport=8080 dport=1",
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasSharedSNATEntry(tt.out, vip, destination); got != tt.want {
				t.Fatalf("hasSharedSNATEntry() = %v, want %v", got, tt.want)
			}
		})
	}
}
