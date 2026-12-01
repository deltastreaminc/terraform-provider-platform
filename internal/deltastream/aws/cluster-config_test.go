package aws

import (
	"reflect"
	"testing"
)

func TestParseClusterConfigOverrides(t *testing.T) {
	tests := []struct {
		name    string
		secret  string
		want    map[string]string
		wantErr bool
	}{
		{name: "absent", secret: `{"googleClientID":"id"}`},
		{name: "empty", secret: `{"configOverrides":{}}`, want: map[string]string{}},
		{name: "strings and alarms", secret: `{"configOverrides":{"o11yNodeTaint":"managed-prometheus","o11yNodeAffinityLabelValue":"\"false\"","alarmOverrides":{"nodes":"24"}}}`, want: map[string]string{"o11yNodeTaint": "managed-prometheus", "o11yNodeAffinityLabelValue": `"false"`}},
		{name: "invalid value", secret: `{"configOverrides":{"o11yNodeTaint":42}}`, wantErr: true},
		{name: "null value", secret: `{"configOverrides":{"o11yNodeTaint":null}}`, wantErr: true},
		{name: "invalid map", secret: `{"configOverrides":"bad"}`, wantErr: true},
		{name: "null map", secret: `{"configOverrides":null}`, wantErr: true},
		{name: "invalid secret", secret: `{broken`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseClusterConfigOverrides([]byte(tt.secret))
			if (err != nil) != tt.wantErr {
				t.Fatalf("parseClusterConfigOverrides() error = %v, wantErr %t", err, tt.wantErr)
			}
			if !tt.wantErr && !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseClusterConfigOverrides() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestApplyClusterConfigOverrides(t *testing.T) {
	data := map[string][]byte{
		"o11yNodeTaint":              []byte("CriticalAddonsOnly"),
		"o11yNodeAffinityLabelValue": []byte(`"true"`),
	}
	applyClusterConfigOverrides(data, map[string]string{
		"o11yNodeTaint":              "managed-prometheus",
		"o11yNodeAffinityLabelValue": `"false"`,
		"unknown":                    "ignored",
	})
	if got := string(data["o11yNodeTaint"]); got != "managed-prometheus" {
		t.Errorf("o11yNodeTaint = %q, want managed-prometheus", got)
	}
	if got := string(data["o11yNodeAffinityLabelValue"]); got != `"false"` {
		t.Errorf("o11yNodeAffinityLabelValue = %q, want quoted false", got)
	}
	if _, present := data["unknown"]; present {
		t.Error("unknown override added to cluster settings")
	}

	freshData := map[string][]byte{"o11yNodeTaint": []byte("CriticalAddonsOnly")}
	applyClusterConfigOverrides(freshData, nil)
	if got := string(freshData["o11yNodeTaint"]); got != "CriticalAddonsOnly" {
		t.Errorf("cleared override left o11yNodeTaint = %q", got)
	}
}
