package manifest

import "testing"

func TestValidate_RefusesAPathTheIngressCannotExpress(t *testing.T) {
	cases := map[string]*RouteSpec{
		"internal path is relative":    {InternalPaths: []string{"admin"}},
		"internal path ends the rule":  {InternalPaths: []string{"/ad`min"}},
		"internal path is whole route": {InternalPaths: []string{"/"}},
		"public path is relative":      {PublicPaths: []string{"actuator/prometheus"}},
		"no-auth path is relative":     {NoAuthPaths: []string{"billing/webhook"}},
	}
	for name, route := range cases {
		t.Run(name, func(t *testing.T) {
			m := &Manifest{
				Project: "acme", Environment: "test",
				Apps: map[string]AppSpec{"api": {Image: "nginx:1", Port: 80, Route: route}},
			}
			if err := Validate(m); err == nil {
				t.Fatal("Validate = nil, want an error naming the app and the path")
			}
		})
	}
}

func TestValidate_AcceptsAWorkableRoute(t *testing.T) {
	m := &Manifest{
		Project: "acme", Environment: "test",
		Apps: map[string]AppSpec{"api": {Image: "nginx:1", Port: 80, Route: &RouteSpec{
			InternalPaths: []string{"/admin", "/internal/"},
			PublicPaths:   []string{"/actuator/prometheus"},
			NoAuthPaths:   []string{"/billing/webhook"},
		}}},
	}
	if err := Validate(m); err != nil {
		t.Fatalf("Validate = %v, want nil", err)
	}
}

func TestClosedRouteRoundTrips(t *testing.T) {
	m := &Manifest{Project: "shop", Apps: map[string]AppSpec{"pay": {
		Image: "pay:1", Port: 8080,
		Route: &RouteSpec{Host: "pay.example.com", Closed: true, PublicPaths: []string{"/webhooks/stripe"}},
	}}}

	spec := Convert(m, "shop-test", nil)[0].Object.Object["spec"].(map[string]interface{})
	route := spec["route"].(map[string]interface{})
	if route["closed"] != true {
		t.Fatalf("convert lost closed: %v", route)
	}
	if got := exportRoute(spec); got == nil || !got.Closed {
		t.Fatalf("export lost closed: %+v", got)
	}
}

func TestNoAuthPathsRoundTrip(t *testing.T) {
	m := &Manifest{Project: "shop", Apps: map[string]AppSpec{"pay": {
		Image: "pay:1", Port: 8080,
		Route: &RouteSpec{Host: "pay.example.com", BasicAuth: true, NoAuthPaths: []string{"/billing/webhook/"}},
	}}}

	spec := Convert(m, "shop-test", nil)[0].Object.Object["spec"].(map[string]interface{})
	if got := exportRoute(spec); got == nil || len(got.NoAuthPaths) != 1 || got.NoAuthPaths[0] != "/billing/webhook" {
		t.Fatalf("noAuthPaths after a round trip: %+v", got)
	}
}
