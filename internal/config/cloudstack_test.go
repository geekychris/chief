package config

import "testing"

func TestCloudStackEndpointLookup(t *testing.T) {
	one := CloudStackConfig{Endpoints: []CloudStackEndpoint{{Name: "home", URL: "http://h"}}}
	if ep, err := one.Endpoint(""); err != nil || ep.Name != "home" {
		t.Fatalf("single endpoint should be implicit default: %v %v", ep, err)
	}
	two := CloudStackConfig{Default: "work", Endpoints: []CloudStackEndpoint{{Name: "home"}, {Name: "work"}}}
	if ep, _ := two.Endpoint(""); ep.Name != "work" {
		t.Fatalf("default = %v", ep)
	}
	if ep, _ := two.Endpoint("home"); ep.Name != "home" {
		t.Fatalf("named = %v", ep)
	}
	if _, err := two.Endpoint("nope"); err == nil {
		t.Fatal("unknown endpoint should error")
	}
	if _, err := (CloudStackConfig{Endpoints: two.Endpoints}).Endpoint(""); err == nil {
		t.Fatal("ambiguous default should error")
	}
}
