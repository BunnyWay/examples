package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestConfigVersionTriggers checks which writes bump config_version.
func TestConfigVersionTriggers(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	var z Zone
	cert := func() string { return z.Hostnames[0] }

	tests := []struct {
		name  string
		write func() error
		bumps bool
	}{
		{"create zone", func() error {
			z = newZone("trigger")
			return s.CreateZone(ctx, &z)
		}, true},
		{"update zone", func() error {
			z.CacheTTLSeconds = 120
			return s.UpdateZone(ctx, &z)
		}, true},
		{"insert hostname", func() error {
			_, err := s.db.ExecContext(ctx, `INSERT INTO hostnames (hostname, zone_id) VALUES (?, ?)`,
				"extra."+z.Name+".example.test", z.ID)
			return err
		}, true},
		{"delete hostname", func() error {
			_, err := s.db.ExecContext(ctx, `DELETE FROM hostnames WHERE hostname = ?`, "extra."+z.Name+".example.test")
			return err
		}, true},
		{"insert certificate", func() error {
			return s.SaveIssuedCertificate(ctx, cert(), "CERT1", "KEY1", time.Now().Add(time.Hour))
		}, true},
		{"mark certificate failed", func() error {
			return s.MarkCertificateFailed(ctx, cert(), "rate limited", time.Now().Add(time.Hour))
		}, false},
		{"mark certificate pending", func() error {
			return s.MarkCertificatePending(ctx, cert(), time.Now().Add(time.Hour))
		}, false},
		{"save same certificate again", func() error {
			return s.SaveIssuedCertificate(ctx, cert(), "CERT1", "KEY1", time.Now().Add(time.Hour))
		}, false},
		{"renew certificate", func() error {
			return s.SaveIssuedCertificate(ctx, cert(), "CERT2", "KEY2", time.Now().Add(2*time.Hour))
		}, true},
		{"purge url", func() error {
			_, err := s.CreatePurge(ctx, z.ID, PurgeURL, "/a")
			return err
		}, false},
		{"purge all", func() error {
			_, err := s.PurgeZone(ctx, z.ID)
			return err
		}, true},
		{"heartbeat", func() error {
			return s.Heartbeat(ctx, Node{ID: unique("node"), Region: "de"})
		}, false},
		{"stats", func() error {
			return s.AddStats(ctx, []TrafficRow{{ZoneID: z.ID, NodeID: "n", Minute: time.Now(), Traffic: Traffic{Requests: 1}}})
		}, false},
		{"challenge", func() error {
			return s.PutChallenge(ctx, unique("tok"), "auth", cert())
		}, false},
		{"set meta", func() error {
			return s.SetMeta(ctx, unique("key"), "v")
		}, false},
		{"delete certificate", func() error {
			return s.DeleteCertificate(ctx, cert())
		}, true},
		{"delete zone", func() error {
			return s.DeleteZone(ctx, z.ID)
		}, true},
	}
	t.Cleanup(func() { _ = s.DeleteZone(ctx, z.ID) })

	for _, tt := range tests {
		before := configVersion(t, s)
		if err := tt.write(); err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		after := configVersion(t, s)
		if bumped := after > before; bumped != tt.bumps {
			t.Errorf("%s: config_version %d -> %d, want bump=%v", tt.name, before, after, tt.bumps)
		}
	}
}

func TestVersionsAndSnapshot(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	enabled := createZone(t, s, newZone("snap-on"))
	disabledZone := newZone("snap-off")
	disabledZone.Enabled = false
	disabled := createZone(t, s, disabledZone)

	host := enabled.Hostnames[0]
	if err := s.SaveIssuedCertificate(ctx, host, "CERT", "KEY", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	pendingHost := disabled.Hostnames[0]
	if err := s.MarkCertificatePending(ctx, pendingHost, time.Now()); err != nil {
		t.Fatal(err)
	}
	purge, err := s.CreatePurge(ctx, enabled.ID, PurgeURL, "/x")
	if err != nil {
		t.Fatal(err)
	}

	v, err := s.Versions(ctx)
	if err != nil {
		t.Fatalf("Versions: %v", err)
	}
	if v.MaxPurgeID < purge.ID || v.ConfigVersion < 1 {
		t.Errorf("Versions = %+v, want MaxPurgeID >= %d", v, purge.ID)
	}

	snap, err := s.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.ConfigVersion != v.ConfigVersion {
		t.Errorf("Snapshot.ConfigVersion = %d, want %d", snap.ConfigVersion, v.ConfigVersion)
	}
	i := slices.IndexFunc(snap.Zones, func(z Zone) bool { return z.ID == enabled.ID })
	if i < 0 {
		t.Fatal("snapshot is missing the enabled zone")
	}
	if !slices.Equal(snap.Zones[i].Hostnames, enabled.Hostnames) {
		t.Errorf("snapshot hostnames = %v, want %v", snap.Zones[i].Hostnames, enabled.Hostnames)
	}
	if slices.ContainsFunc(snap.Zones, func(z Zone) bool { return z.ID == disabled.ID }) {
		t.Error("snapshot contains a disabled zone")
	}
	j := slices.IndexFunc(snap.Certificates, func(c Certificate) bool { return c.Hostname == host })
	if j < 0 || snap.Certificates[j].CertPEM != "CERT" || snap.Certificates[j].KeyPEM != "KEY" {
		t.Error("snapshot is missing the issued certificate")
	}
	if slices.ContainsFunc(snap.Certificates, func(c Certificate) bool { return c.Hostname == pendingHost }) {
		t.Error("snapshot contains a certificate without material")
	}

	// A failing renewal keeps the old certificate in the snapshot.
	if err := s.MarkCertificateFailed(ctx, host, "boom", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	snap, err = s.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(snap.Certificates, func(c Certificate) bool { return c.Hostname == host }) {
		t.Error("snapshot dropped a certificate whose renewal failed")
	}
}

func TestNodes(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	n := Node{
		ID:            unique("node"),
		Region:        "de",
		StartedAt:     time.Now().Add(-time.Minute).Truncate(time.Second),
		ConfigVersion: 3,
		LastPurgeID:   7,
		Status:        "ok",
		CacheBytes:    1 << 40,
		NginxVersion:  "1.27.0",
		AppID:         "app-123",
		PodID:         "pod-abc",
		Zone:          "de-1",
		PodIP:         "10.0.0.5",
		HostIP:        "203.0.113.7",
		// Values come from the environment: oversized ones are capped.
		PublicEndpoints: strings.Repeat("x", 5000),
	}
	for i := range 2 {
		n.ConfigVersion += int64(i)
		if err := s.Heartbeat(ctx, n); err != nil {
			t.Fatalf("Heartbeat: %v", err)
		}
	}

	nodes, err := s.ListNodes(ctx)
	if err != nil {
		t.Fatalf("ListNodes: %v", err)
	}
	i := slices.IndexFunc(nodes, func(got Node) bool { return got.ID == n.ID })
	if i < 0 {
		t.Fatal("ListNodes is missing the node")
	}
	got := nodes[i]
	if got.ConfigVersion != 4 || got.LastPurgeID != 7 || got.CacheBytes != 1<<40 ||
		!got.StartedAt.Equal(n.StartedAt) || time.Since(got.LastSeen) > time.Minute {
		t.Errorf("node = %+v", got)
	}
	if got.AppID != "app-123" || got.PodID != "pod-abc" || got.Zone != "de-1" ||
		got.PodIP != "10.0.0.5" || got.HostIP != "203.0.113.7" || len(got.PublicEndpoints) != maxNodeEndpoints {
		t.Errorf("metadata = %q %q %q %q %q, endpoints %d bytes",
			got.AppID, got.PodID, got.Zone, got.PodIP, got.HostIP, len(got.PublicEndpoints))
	}

	// A node that shuts down gracefully deregisters itself.
	if err := s.DeleteNode(ctx, n.ID); err != nil {
		t.Fatalf("DeleteNode: %v", err)
	}
	nodes, err = s.ListNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(nodes, func(got Node) bool { return got.ID == n.ID }) {
		t.Error("node still listed after DeleteNode")
	}
	if err := s.DeleteNode(ctx, n.ID); err != nil {
		t.Errorf("DeleteNode of a missing node = %v, want nil", err)
	}
	if err := s.Heartbeat(ctx, n); err != nil {
		t.Fatal(err)
	}

	if _, err := s.PruneNodes(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("PruneNodes: %v", err)
	}
	nodes, err = s.ListNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(nodes, func(got Node) bool { return got.ID == n.ID }) {
		t.Error("PruneNodes did not remove the node")
	}
}

func TestChallenges(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	token := unique("token")

	if _, err := s.GetChallenge(ctx, token); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetChallenge(missing) error = %v, want ErrNotFound", err)
	}
	if err := s.PutChallenge(ctx, token, "token.thumbprint", "a.example.test"); err != nil {
		t.Fatalf("PutChallenge: %v", err)
	}
	c, err := s.GetChallenge(ctx, token)
	if err != nil || c.KeyAuth != "token.thumbprint" || c.Hostname != "a.example.test" || c.CreatedAt.IsZero() {
		t.Errorf("GetChallenge = %+v, %v", c, err)
	}
	if err := s.DeleteChallenge(ctx, token); err != nil {
		t.Fatalf("DeleteChallenge: %v", err)
	}
	if _, err := s.GetChallenge(ctx, token); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetChallenge after delete error = %v, want ErrNotFound", err)
	}

	if err := s.PutChallenge(ctx, token, "x", "a.example.test"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PruneChallenges(ctx, time.Now().Add(time.Minute)); err != nil || n < 1 {
		t.Errorf("PruneChallenges = %d, %v; want >= 1", n, err)
	}
	if _, err := s.GetChallenge(ctx, token); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetChallenge after prune error = %v, want ErrNotFound", err)
	}
}
