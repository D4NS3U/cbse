// Copyright 2025-2026 Daniel Seufferth
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package rbac

import (
	"context"
	"errors"
	"fmt"
	"testing"

	authv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

// policyClient builds a fake kubernetes.Interface whose SelfSubjectAccessReview
// responses are decided by the supplied policy function. A policy returns
// (allowed, reason). The "default" behaviour when the policy returns ok=false
// is to deny.
func policyClient(policy func(c Check) (allowed bool, reason string)) kubernetes.Interface {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("create", "selfsubjectaccessreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		ca := action.(clienttesting.CreateAction)
		ssar := ca.GetObject().(*authv1.SelfSubjectAccessReview)
		ra := ssar.Spec.ResourceAttributes
		if ra == nil {
			return true, &authv1.SelfSubjectAccessReview{Status: authv1.SubjectAccessReviewStatus{Allowed: false, Reason: "no resource attributes"}}, nil
		}
		c := Check{Group: ra.Group, Resource: ra.Resource, Verb: ra.Verb, Name: ra.Name, Subresource: ra.Subresource, Namespace: ra.Namespace}
		allowed, reason := policy(c)
		return true, &authv1.SelfSubjectAccessReview{
			Status: authv1.SubjectAccessReviewStatus{Allowed: allowed, Reason: reason},
		}, nil
	})
	return cs
}

func errClient(err error) kubernetes.Interface {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("create", "selfsubjectaccessreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, err
	})
	return cs
}

func TestRequiredChecksCoversExactContract(t *testing.T) {
	const watchNS = "cbse-system"
	checks := RequiredChecks(watchNS)
	want := []Check{
		{Group: Alpha4ExperimentGroup, Resource: "simulationexperiments", Verb: "get"},
		{Group: Alpha4ExperimentGroup, Resource: "simulationexperiments", Verb: "list"},
		{Group: Alpha4ExperimentGroup, Resource: "simulationexperiments", Verb: "watch"},
		{Group: Alpha4ExperimentGroup, Resource: "simulationexperiments", Verb: "patch"},
		{Group: Alpha4ExperimentGroup, Resource: "simulationexperiments", Verb: "patch", Subresource: "status"},
		{Group: "batch", Resource: "jobs", Verb: "create"},
		{Group: "batch", Resource: "jobs", Verb: "delete"},
		{Group: "batch", Resource: "jobs", Verb: "get"},
		{Group: "batch", Resource: "jobs", Verb: "list"},
		{Group: "batch", Resource: "jobs", Verb: "watch"},
		{Group: "", Resource: "configmaps", Verb: "create"},
		{Group: "", Resource: "configmaps", Verb: "get"},
		{Group: "", Resource: "configmaps", Verb: "list"},
		{Group: "", Resource: "configmaps", Verb: "delete"},
		{Group: "", Resource: "secrets", Verb: "get", Name: RegistrySecretName},
		{Group: "", Resource: "serviceaccounts", Verb: "get"},
	}
	for i := range want {
		want[i].Namespace = watchNS
	}
	if len(checks) != len(want) {
		t.Fatalf("RequiredChecks has %d entries, want %d", len(checks), len(want))
	}
	for i, c := range checks {
		if c != want[i] {
			t.Fatalf("check %d = %+v, want %+v", i, c, want[i])
		}
	}
}

// TestRequiredChecksScopesEveryCheckToNamespace pins the v0.1 namespaced
// contract: every required check carries the given release namespace, and no
// check is cluster-wide.
func TestRequiredChecksScopesEveryCheckToNamespace(t *testing.T) {
	for _, ns := range []string{"cbse-system", "a", "exp-ns-2"} {
		for _, c := range RequiredChecks(ns) {
			if c.Namespace != ns {
				t.Fatalf("check %+v has Namespace %q, want %q", c, c.Namespace, ns)
			}
		}
	}
}

func TestVerifyAllAllowedReturnsNil(t *testing.T) {
	cs := policyClient(func(c Check) (bool, string) { return true, "ok" })
	if _, err := Verify(context.Background(), cs, "cbse-system"); err != nil {
		t.Fatalf("Verify with all allowed: unexpected error %v", err)
	}
}

func TestVerifyDeniedJobDeleteIsFatal(t *testing.T) {
	cs := policyClient(func(c Check) (bool, string) {
		if c.Group == "batch" && c.Resource == "jobs" && c.Verb == "delete" {
			return false, "RBAC: missing jobs/delete"
		}
		return true, "ok"
	})
	_, err := Verify(context.Background(), cs, "cbse-system")
	if err == nil {
		t.Fatal("expected fatal error when jobs/delete is denied")
	}
	var sae *StartupAuthorizationError
	if !errors.As(err, &sae) {
		t.Fatalf("error type %T, want *StartupAuthorizationError", err)
	}
	if len(sae.Failures) != 1 {
		t.Fatalf("failures = %d, want 1", len(sae.Failures))
	}
	f := sae.Failures[0]
	if f.Check.Verb != "delete" || f.Check.Resource != "jobs" {
		t.Fatalf("failed check = %+v, want jobs/delete", f.Check)
	}
	if f.Allowed {
		t.Fatal("denied check reported Allowed=true")
	}
}

func TestVerifyDeniedExperimentPatchIsFatal(t *testing.T) {
	cs := policyClient(func(c Check) (bool, string) {
		if c.Group == Alpha4ExperimentGroup && c.Verb == "patch" {
			return false, "no experiment patch"
		}
		return true, "ok"
	})
	if _, err := Verify(context.Background(), cs, "cbse-system"); err == nil {
		t.Fatal("expected fatal error when experiment patch is denied")
	}
}

func TestVerifyDeniedConfigMapVerbIsFatal(t *testing.T) {
	cs := policyClient(func(c Check) (bool, string) {
		if c.Resource == "configmaps" && c.Verb == "delete" {
			return false, "RBAC: missing configmaps/delete"
		}
		return true, "ok"
	})
	_, err := Verify(context.Background(), cs, "cbse-system")
	if err == nil {
		t.Fatal("expected fatal error when configmaps/delete is denied")
	}
	var sae *StartupAuthorizationError
	if !errors.As(err, &sae) {
		t.Fatalf("error type %T, want *StartupAuthorizationError", err)
	}
	if len(sae.Failures) != 1 {
		t.Fatalf("failures = %d, want 1", len(sae.Failures))
	}
	if sae.Failures[0].Check.Resource != "configmaps" || sae.Failures[0].Check.Verb != "delete" {
		t.Fatalf("failed check = %+v, want configmaps/delete", sae.Failures[0].Check)
	}
}

func TestVerifyDeniedExperimentStatusPatchIsFatal(t *testing.T) {
	cs := policyClient(func(c Check) (bool, string) {
		if c.Group == Alpha4ExperimentGroup && c.Verb == "patch" && c.Subresource == "status" {
			return false, "no experiment status patch"
		}
		return true, "ok"
	})
	_, err := Verify(context.Background(), cs, "cbse-system")
	if err == nil {
		t.Fatal("expected fatal error when the experiment status patch is denied")
	}
	var sae *StartupAuthorizationError
	if !errors.As(err, &sae) {
		t.Fatalf("error type %T, want *StartupAuthorizationError", err)
	}
	if len(sae.Failures) != 1 {
		t.Fatalf("failures = %d, want 1", len(sae.Failures))
	}
	f := sae.Failures[0]
	if f.Check.Verb != "patch" || f.Check.Subresource != "status" {
		t.Fatalf("failed check = %+v, want simulationexperiments/status patch", f.Check)
	}
}

func TestVerifyDeniedSecretGetOnWrongNameSucceedsForNamedCheck(t *testing.T) {
	// The Secret check is constrained by resourceName. A policy that allows get
	// only on cbse-registry-auth must pass Verify; one that denies the named
	// check must fail.
	cs := policyClient(func(c Check) (bool, string) {
		if c.Resource == "secrets" {
			if c.Name == RegistrySecretName {
				return true, "ok"
			}
			return false, "wrong secret name"
		}
		return true, "ok"
	})
	if _, err := Verify(context.Background(), cs, "cbse-system"); err != nil {
		t.Fatalf("Verify with named-secret allowed: %v", err)
	}
}

func TestVerifyAggregatesMultipleDenials(t *testing.T) {
	cs := policyClient(func(c Check) (bool, string) {
		// Deny every verb on jobs and the secret.
		if c.Resource == "jobs" || c.Resource == "secrets" {
			return false, "denied"
		}
		return true, "ok"
	})
	_, err := Verify(context.Background(), cs, "cbse-system")
	if err == nil {
		t.Fatal("expected error")
	}
	var sae *StartupAuthorizationError
	if !errors.As(err, &sae) {
		t.Fatalf("error type %T, want *StartupAuthorizationError", err)
	}
	// jobs has 5 verbs + secrets get = 6 denials.
	if len(sae.Failures) != 6 {
		t.Fatalf("failures = %d, want 6", len(sae.Failures))
	}
}

func TestVerifyReviewCallErrorIsFatal(t *testing.T) {
	cs := errClient(errors.New("apiserver unavailable"))
	_, err := Verify(context.Background(), cs, "cbse-system")
	if err == nil {
		t.Fatal("expected fatal error when the review call fails")
	}
	var sae *StartupAuthorizationError
	if !errors.As(err, &sae) {
		t.Fatalf("error type %T, want *StartupAuthorizationError", err)
	}
	if len(sae.Failures) == 0 {
		t.Fatal("expected at least one failure")
	}
	for _, f := range sae.Failures {
		if f.Err == nil {
			t.Fatal("expected Err set on each review-call failure")
		}
	}
}

func TestVerifyEvaluatesEveryRequiredCheck(t *testing.T) {
	const watchNS = "cbse-system"
	seen := map[Check]bool{}
	cs := policyClient(func(c Check) (bool, string) {
		seen[Check{Group: c.Group, Resource: c.Resource, Verb: c.Verb, Name: c.Name, Subresource: c.Subresource}] = true
		return true, "ok"
	})
	if _, err := Verify(context.Background(), cs, watchNS); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	for _, c := range RequiredChecks(watchNS) {
		key := Check{Group: c.Group, Resource: c.Resource, Verb: c.Verb, Name: c.Name, Subresource: c.Subresource}
		if !seen[key] {
			t.Fatalf("check not evaluated: %+v", c)
		}
	}
	if len(seen) != len(RequiredChecks(watchNS)) {
		t.Fatalf("evaluated %d distinct checks, want %d", len(seen), len(RequiredChecks(watchNS)))
	}
}

// TestVerifyScopesEveryReviewToTheReleaseNamespace pins the v0.1 runtime
// contract: every SelfSubjectAccessReview issued at startup carries the
// release namespace, so a namespaced Role is sufficient and no cluster-wide
// authorization is required.
func TestVerifyScopesEveryReviewToTheReleaseNamespace(t *testing.T) {
	const watchNS = "cbse-system"
	var seen []string
	cs := policyClient(func(c Check) (bool, string) {
		seen = append(seen, c.Namespace)
		return true, "ok"
	})
	if _, err := Verify(context.Background(), cs, watchNS); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if len(seen) != len(RequiredChecks(watchNS)) {
		t.Fatalf("issued %d reviews, want %d", len(seen), len(RequiredChecks(watchNS)))
	}
	for _, ns := range seen {
		if ns != watchNS {
			t.Fatalf("review issued with namespace %q, want %q", ns, watchNS)
		}
	}
}

// TestVerifyRejectsEmptyNamespace pins that the SM has no cluster-wide
// fallback: an empty watch namespace is a wiring error, not a silent
// upgrade to cluster-wide checks.
func TestVerifyRejectsEmptyNamespace(t *testing.T) {
	cs := policyClient(func(c Check) (bool, string) { return true, "ok" })
	if _, err := Verify(context.Background(), cs, ""); err == nil {
		t.Fatal("Verify with an empty namespace must return an error")
	}
}

func TestStartupAuthorizationErrorMessage(t *testing.T) {
	e := &StartupAuthorizationError{Failures: []Decision{
		{Check: Check{Group: "batch", Resource: "jobs", Verb: "delete"}, Reason: "missing"},
	}}
	if e.Error() == "" {
		t.Fatal("empty error message")
	}
	// Multiple failures produce a multi-line message.
	e2 := &StartupAuthorizationError{Failures: []Decision{
		{Check: Check{Group: "batch", Resource: "jobs", Verb: "delete"}, Reason: "a"},
		{Check: Check{Group: "batch", Resource: "jobs", Verb: "create"}, Reason: "b"},
	}}
	msg := e2.Error()
	if msg == "" {
		t.Fatal("empty multi-failure message")
	}
	if !contains(msg, "2 startup authorization checks failed") {
		t.Fatalf("multi-failure message not aggregated: %s", msg)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}

var _ = fmt.Sprintf
