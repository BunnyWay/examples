package store

import (
	"context"
	"slices"
	"testing"
	"time"
)

func TestHostnamesNeedingCertificate(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	now := time.Now()
	const renewBefore = 30 * 24 * time.Hour

	z := newZone("certs")
	host := func(label string) string { return label + "." + z.Name + ".example.test" }
	z.Hostnames = []string{
		host("new"), host("fresh"), host("expiring"), host("failed-later"),
		host("failed-due"), host("pending"), host("pending-stale"),
	}
	z = createZone(t, s, z)

	noTLS := newZone("certs-notls")
	noTLS.AutoTLS = false
	noTLS = createZone(t, s, noTLS)

	disabled := newZone("certs-off")
	disabled.Enabled = false
	disabled = createZone(t, s, disabled)

	setup := []error{
		s.SaveIssuedCertificate(ctx, host("fresh"), "C", "K", now.Add(60*24*time.Hour)),
		s.SaveIssuedCertificate(ctx, host("expiring"), "C", "K", now.Add(10*24*time.Hour)),
		s.MarkCertificateFailed(ctx, host("failed-later"), "boom", now.Add(time.Hour)),
		s.MarkCertificateFailed(ctx, host("failed-due"), "boom", now.Add(-time.Minute)),
		s.MarkCertificatePending(ctx, host("pending"), now.Add(time.Hour)),
		s.MarkCertificatePending(ctx, host("pending-stale"), now.Add(-time.Minute)),
	}
	for i, err := range setup {
		if err != nil {
			t.Fatalf("setup %d: %v", i, err)
		}
	}

	all, err := s.HostnamesNeedingCertificate(ctx, renewBefore)
	if err != nil {
		t.Fatalf("HostnamesNeedingCertificate: %v", err)
	}
	ours := map[string]bool{}
	for _, h := range append(append(z.Hostnames, noTLS.Hostnames...), disabled.Hostnames...) {
		ours[h] = true
	}
	var got []string
	for _, h := range all {
		if ours[h] {
			got = append(got, h)
		}
	}
	want := []string{host("expiring"), host("failed-due"), host("new"), host("pending-stale")}
	if !slices.Equal(got, want) {
		t.Errorf("hostnames needing a certificate = %v\nwant %v", got, want)
	}
}

func TestCertificateLifecycle(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	z := createZone(t, s, newZone("certlife"))
	h := z.Hostnames[0]
	notAfter := time.Now().Add(90 * 24 * time.Hour).Truncate(time.Second)

	if err := s.MarkCertificateFailed(ctx, h, "first", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkCertificateFailed(ctx, h, "second", time.Now()); err != nil {
		t.Fatal(err)
	}
	c, err := s.GetCertificate(ctx, h)
	if err != nil || c.Status != CertFailed || c.Attempts != 2 || c.LastError != "second" || c.CertPEM != "" {
		t.Errorf("after two failures: %+v, %v", c, err)
	}

	if err := s.SaveIssuedCertificate(ctx, h, "CERT", "KEY", notAfter); err != nil {
		t.Fatal(err)
	}
	c, err = s.GetCertificate(ctx, h)
	if err != nil || c.Status != CertIssued || c.Attempts != 0 || c.LastError != "" ||
		c.CertPEM != "CERT" || !c.NotAfter.Equal(notAfter) || c.IssuedAt.IsZero() {
		t.Errorf("after issuance: %+v, %v", c, err)
	}

	certs, err := s.ListCertificates(ctx)
	if err != nil || !slices.ContainsFunc(certs, func(c Certificate) bool { return c.Hostname == h }) {
		t.Errorf("ListCertificates is missing %s (err %v)", h, err)
	}
}
