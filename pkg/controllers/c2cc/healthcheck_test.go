package c2cc

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	microshiftv1alpha1 "github.com/openshift/microshift/pkg/apis/microshift/v1alpha1"
	"github.com/openshift/microshift/pkg/config"
	fakeclientset "github.com/openshift/microshift/pkg/generated/clientset/versioned/fake"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilvalidation "k8s.io/apimachinery/pkg/util/validation"
	ktesting "k8s.io/client-go/testing"
)

func TestCrNameForRemote(t *testing.T) {
	tests := []struct {
		name     string
		nextHop  string
		expected string
	}{
		{"IPv4", "10.100.0.2", "c2cc-10-100-0-2"},
		{"IPv6", "fd00::2", "c2cc-fd00--2"},
		{"IPv6 full", "2001:db8::1", "c2cc-2001-db8--1"},
		{"IPv6 trailing compression", "2001:db8:1:2:3:4::", "c2cc-2001-db8-1-2-3-4--0"},
		{"IPv6 trailing compression short", "fd00:1::", "c2cc-fd00-1--0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ip := net.ParseIP(tt.nextHop)
			require.NotNil(t, ip)
			got := crNameForRemote(ip)
			assert.Equal(t, tt.expected, got)
			assert.Empty(t, utilvalidation.IsDNS1123Subdomain(got),
				"generated name must be a valid DNS subdomain")
		})
	}
}

func TestCrNameForRemotePreservesValidNames(t *testing.T) {
	legacyName := func(ip net.IP) string {
		s := strings.ReplaceAll(ip.String(), ".", "-")
		s = strings.ReplaceAll(s, ":", "-")
		return "c2cc-" + s
	}

	for _, nextHop := range []string{
		"10.100.0.2",
		"192.168.1.1",
		"fd00::2",
		"2001:db8::1",
		"fd00::1:0",
		"fd00:1::1",
		"2001:db8:1:2:3:4:5:6",
		"::1",
	} {
		ip := net.ParseIP(nextHop)
		require.NotNil(t, ip)
		legacy := legacyName(ip)
		require.Empty(t, utilvalidation.IsDNS1123Subdomain(legacy),
			"compatibility cases must have been valid before the fix")
		assert.Equal(t, legacy, crNameForRemote(ip),
			"currently valid names must not change")
	}
}

func TestCrNameForRemoteDistinctNames(t *testing.T) {
	nextHops := []string{
		"10.100.0.2",
		"fd00::2",
		"2001:db8::1",
		"fd00::1:0",
		"fd00:1::",
		"fd00:1::1",
		"2001:db8:1:2:3:4::",
		"2001:db8:1:2:3:4::1",
		"::",
		"::1",
	}

	names := make(map[string]string, len(nextHops))
	for _, nextHop := range nextHops {
		ip := net.ParseIP(nextHop)
		require.NotNil(t, ip)
		name := crNameForRemote(ip)
		assert.Empty(t, utilvalidation.IsDNS1123Subdomain(name))
		if other, ok := names[name]; ok {
			t.Fatalf("next hops %q and %q both map to %q", other, nextHop, name)
		}
		names[name] = nextHop
	}
}

func TestBuildDesiredCRs(t *testing.T) {
	cfg := &config.Config{
		C2CC: config.C2CC{
			ResolvedProbeInterval: 15 * time.Second,
			Resolved: []config.ResolvedRemoteCluster{
				{
					NextHops:       map[int]net.IP{2: net.ParseIP("10.100.0.2")},
					ClusterNetwork: []*net.IPNet{parseCIDR(t, "10.45.0.0/16")},
					ProbeIPs:       map[int]string{2: "10.46.0.11"},
				},
				{
					NextHops:       map[int]net.IP{2: net.ParseIP("10.100.0.3")},
					ClusterNetwork: []*net.IPNet{parseCIDR(t, "10.55.0.0/16")},
					ProbeIPs:       map[int]string{2: "10.47.0.11"},
				},
				{
					NextHops:       map[int]net.IP{netlink.FAMILY_V6: net.ParseIP("fd00:1::")},
					ClusterNetwork: []*net.IPNet{parseCIDR(t, "fd03::/48")},
					ProbeIPs:       map[int]string{netlink.FAMILY_V6: "fd04::b"},
				},
			},
		},
	}

	mgr := newHealthcheckCRManager(nil, cfg)
	desired := mgr.buildDesiredCRs()

	assert.Len(t, desired, 3)
	for name, cr := range desired {
		assert.Empty(t, utilvalidation.IsDNS1123Subdomain(name),
			"map key must be a valid DNS subdomain")
		assert.Empty(t, utilvalidation.IsDNS1123Subdomain(cr.Name),
			"ObjectMeta.Name must be a valid DNS subdomain")
	}

	cr1, ok := desired["c2cc-10-100-0-2"]
	require.True(t, ok, "expected CR for 10.100.0.2")
	assert.Equal(t, []string{"10.46.0.11:8080"}, cr1.Spec.ProbeTargets)
	assert.Equal(t, 15*time.Second, cr1.Spec.ProbeInterval.Duration)
	assert.Equal(t, managerName, cr1.Labels[managedByLabel])

	cr2, ok := desired["c2cc-10-100-0-3"]
	require.True(t, ok, "expected CR for 10.100.0.3")
	assert.Equal(t, []string{"10.47.0.11:8080"}, cr2.Spec.ProbeTargets)
	assert.Equal(t, 15*time.Second, cr2.Spec.ProbeInterval.Duration)

	cr3, ok := desired["c2cc-fd00-1--0"]
	require.True(t, ok, "expected CR for IPv6-only next hop fd00:1::")
	assert.Equal(t, "c2cc-fd00-1--0", cr3.Name)
	assert.Empty(t, utilvalidation.IsDNS1123Subdomain(cr3.Name))
	assert.Equal(t, []string{"[fd04::b]:8080"}, cr3.Spec.ProbeTargets)
	assert.Equal(t, 15*time.Second, cr3.Spec.ProbeInterval.Duration)
}

func newFakeClientset(objects ...runtime.Object) *fakeclientset.Clientset {
	return fakeclientset.NewSimpleClientset(objects...)
}

func TestReconcileCreatesNewCRs(t *testing.T) {
	cs := newFakeClientset()
	cfg := &config.Config{
		C2CC: config.C2CC{
			ResolvedProbeInterval: 10 * time.Second,
			Resolved: []config.ResolvedRemoteCluster{
				{
					NextHops:       map[int]net.IP{2: net.ParseIP("10.100.0.2")},
					ClusterNetwork: []*net.IPNet{parseCIDR(t, "10.45.0.0/16")},
					ProbeIPs:       map[int]string{2: "10.46.0.11"},
				},
			},
		},
	}

	mgr := newHealthcheckCRManager(cs.MicroshiftV1alpha1(), cfg)
	err := mgr.reconcile(context.Background())
	require.NoError(t, err)

	var creates int
	for _, a := range cs.Actions() {
		if a.GetVerb() == "create" {
			creates++
			cr := a.(ktesting.CreateAction).GetObject().(*microshiftv1alpha1.RemoteCluster)
			assert.Equal(t, "c2cc-10-100-0-2", cr.Name)
			assert.Equal(t, []string{"10.46.0.11:8080"}, cr.Spec.ProbeTargets)
		}
	}
	assert.Equal(t, 1, creates)
}

func TestReconcileDeletesStaleCRs(t *testing.T) {
	staleCR := &microshiftv1alpha1.RemoteCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "c2cc-10-100-0-99",
			Labels: map[string]string{managedByLabel: managerName},
		},
		Spec: microshiftv1alpha1.RemoteClusterSpec{
			ProbeTargets:  []string{"10.99.0.11:8080"},
			ProbeInterval: metav1.Duration{Duration: 10 * time.Second},
		},
	}
	cs := newFakeClientset(staleCR)

	cfg := &config.Config{
		C2CC: config.C2CC{
			ResolvedProbeInterval: 10 * time.Second,
			Resolved:              []config.ResolvedRemoteCluster{},
		},
	}

	mgr := newHealthcheckCRManager(cs.MicroshiftV1alpha1(), cfg)
	err := mgr.reconcile(context.Background())
	require.NoError(t, err)

	var deletes int
	for _, a := range cs.Actions() {
		if a.GetVerb() == "delete" {
			deletes++
		}
	}
	assert.Equal(t, 1, deletes)
}

func TestReconcileUpdatesCR(t *testing.T) {
	existingCR := &microshiftv1alpha1.RemoteCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "c2cc-10-100-0-2",
			Labels: map[string]string{managedByLabel: managerName},
		},
		Spec: microshiftv1alpha1.RemoteClusterSpec{
			ProbeTargets:  []string{"10.46.0.11:8080"},
			ProbeInterval: metav1.Duration{Duration: 30 * time.Second},
		},
	}
	cs := newFakeClientset(existingCR)

	cfg := &config.Config{
		C2CC: config.C2CC{
			ResolvedProbeInterval: 15 * time.Second,
			Resolved: []config.ResolvedRemoteCluster{
				{
					NextHops:       map[int]net.IP{2: net.ParseIP("10.100.0.2")},
					ClusterNetwork: []*net.IPNet{parseCIDR(t, "10.45.0.0/16")},
					ProbeIPs:       map[int]string{2: "10.46.0.11"},
				},
			},
		},
	}

	mgr := newHealthcheckCRManager(cs.MicroshiftV1alpha1(), cfg)
	err := mgr.reconcile(context.Background())
	require.NoError(t, err)

	var updates int
	for _, a := range cs.Actions() {
		if a.GetVerb() == "update" {
			updates++
			cr := a.(ktesting.UpdateAction).GetObject().(*microshiftv1alpha1.RemoteCluster)
			assert.Equal(t, 15*time.Second, cr.Spec.ProbeInterval.Duration)
		}
	}
	assert.Equal(t, 1, updates)
}

func TestBuildDesiredCRs_DualStack(t *testing.T) {
	cfg := &config.Config{
		C2CC: config.C2CC{
			ResolvedProbeInterval: 10 * time.Second,
			Resolved: []config.ResolvedRemoteCluster{
				{
					NextHops:       map[int]net.IP{2: net.ParseIP("10.100.0.2"), 10: net.ParseIP("fd00::2")},
					ClusterNetwork: []*net.IPNet{parseCIDR(t, "10.45.0.0/16"), parseCIDR(t, "fd03::/48")},
					ProbeIPs:       map[int]string{2: "10.46.0.11", 10: "fd04::b"},
				},
			},
		},
	}

	mgr := newHealthcheckCRManager(nil, cfg)
	desired := mgr.buildDesiredCRs()

	assert.Len(t, desired, 1, "single CR per remote even in dual-stack")

	// CR name should use IPv4 (PrimaryNextHop prefers IPv4)
	cr, ok := desired["c2cc-10-100-0-2"]
	require.True(t, ok, "expected CR named after IPv4 next-hop")

	// ProbeTargets should contain both IPv4 and IPv6 targets
	require.Len(t, cr.Spec.ProbeTargets, 2)
	assert.Contains(t, cr.Spec.ProbeTargets, "10.46.0.11:8080")
	assert.Contains(t, cr.Spec.ProbeTargets, "[fd04::b]:8080") // IPv6 bracketed
}
