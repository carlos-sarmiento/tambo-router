package config

import (
	"strings"
	"testing"
)

func TestFromEnvParallel(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		set     bool
		want    int
		wantErr bool
	}{
		{name: "unset means unknown capacity", set: false, want: 0},
		{name: "minimum", value: "1", want: 1},
		{name: "typical", value: "5", want: 5},
		{name: "maximum", value: "4096", want: 4096},
		{name: "zero is invalid", value: "0", wantErr: true},
		{name: "negative is invalid", value: "-1", wantErr: true},
		{name: "above maximum is invalid", value: "4097", wantErr: true},
		{name: "non-integer is invalid", value: "abc", wantErr: true},
		{name: "float is invalid", value: "5.5", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TAMBO_PARALLEL", tc.value)
			cfg, err := FromEnv()
			if (err != nil) != tc.wantErr {
				t.Fatalf("FromEnv() error = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr && cfg.Parallel != tc.want {
				t.Fatalf("Parallel = %d, want %d", cfg.Parallel, tc.want)
			}
		})
	}
}

func TestFromEnvTrustedProxies(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		want    []string
		wantErr bool
	}{
		{name: "unset means Tambo is the edge", value: "", want: nil},
		{name: "cidr and single addresses", value: " 10.20.0.0/16, 10.0.0.7 ,fd00::/8,", want: []string{"10.20.0.0/16", "10.0.0.7/32", "fd00::/8"}},
		{name: "cidr is masked", value: "10.20.3.4/16", want: []string{"10.20.0.0/16"}},
		{name: "mapped ipv4 is unmapped", value: "::ffff:10.0.0.7", want: []string{"10.0.0.7/32"}},
		{name: "invalid address fails", value: "10.20.0.300", wantErr: true},
		{name: "invalid cidr fails", value: "10.20.0.0/40", wantErr: true},
		{name: "hostname fails", value: "reverse-proxy", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TAMBO_TRUSTED_PROXIES", tc.value)
			cfg, err := FromEnv()
			if (err != nil) != tc.wantErr {
				t.Fatalf("FromEnv() error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			var got []string
			for _, p := range cfg.TrustedProxies {
				got = append(got, p.String())
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("TrustedProxies = %v, want %v", got, tc.want)
			}
		})
	}
}
