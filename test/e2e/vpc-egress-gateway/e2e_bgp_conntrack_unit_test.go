package multus

import "testing"

func TestRouteCoversIP(t *testing.T) {
	tests := []struct {
		name   string
		routes string
		ip     string
		want   bool
	}{
		{
			name:   "prefix route",
			routes: "B>* 10.99.0.0/24 [20/0] via 172.18.0.5, br-vpn onlink, weight 1",
			ip:     "10.99.0.1",
			want:   true,
		},
		{
			name:   "host route",
			routes: "B>* 172.18.0.10/32 [20/0] via 172.18.0.5, br-vpn onlink, weight 1",
			ip:     "172.18.0.10",
			want:   true,
		},
		{
			name:   "unrelated route",
			routes: "C>* 10.241.6.0/24 is directly connected, eth0, weight 1",
			ip:     "10.99.0.1",
			want:   false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := routeCoversIP(tt.routes, tt.ip); got != tt.want {
				t.Fatalf("routeCoversIP() = %v, want %v", got, tt.want)
			}
		})
	}
}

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
