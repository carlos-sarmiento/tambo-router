package config

import "testing"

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
