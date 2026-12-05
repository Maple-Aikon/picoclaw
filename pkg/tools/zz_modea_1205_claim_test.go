package tools

// zz_modea_1205_claim_test.go - Mode A 2026-12-05: per-section CLAIM audit.
//
// Lists EXACTLY which sections of the live store have their CLAIM cut by
// the production digest. It calls the production path directly
// (extractBody -> renderKnowledgeFile -> splitFrontmatter -> splitH2Sections
// -> allocateDigest -> renderDigestAlloc) and the production claim metric
// (tkClaimBytes), so it CANNOT drift the way a Python mirror does.
//
// READ ONLY. It never writes to the store.
//
// Run with:
//   PICOCLAW_TEST_WORKSPACE=/home/maple/.picoclaw/workspace go test ./pkg/tools/ -run TestZZModeA1205Claim -count=1 -v
//
// Optional: TK_CLAIM_ENTRIES=a,b,c restricts the audit to those entries.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestZZModeA1205Claim(t *testing.T) {
	nl := string(rune(10))
	ws := liveStoreWorkspace(t)
	dir := filepath.Join(ws, DefaultKnowledgeDir)

	only := map[string]bool{}
	for _, n := range strings.Split(os.Getenv("TK_CLAIM_ENTRIES"), ",") {
		n = strings.TrimSpace(n)
		if n != "" {
			only[n] = true
		}
	}

	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	total := 0
	broken := 0
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".md")
		if len(only) > 0 && !only[name] {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		body := extractBody(string(raw))
		rendered := renderKnowledgeFile(name, body, time.Now().UTC())
		if len(rendered) <= KnowledgeSizeCap {
			// Under the cap the entry is injected WHOLE: no digest, no
			// plan, therefore no claim can be cut.
			continue
		}
		head, srcBody := splitFrontmatter(rendered)
		secs := splitH2Sections(srcBody)
		room := KnowledgeSizeCap - len(head) - len(truncationMarker)
		plan := allocateDigest(secs, room)
		_, ok := renderDigestAlloc(head, plan, KnowledgeSizeCap)
		if !ok {
			fmt.Printf("FALLBACK %s - every body lost%s", name, nl)
			continue
		}
		total++
		for i, s := range secs {
			if s.heading == "" {
				continue
			}
			bodyText := strings.TrimSpace(s.body)
			if bodyText == "" {
				continue
			}
			claim := tkClaimBytes(bodyText)
			ex := 0
			has := false
			if plan[i].hasBody {
				ex = len(plan[i].excerpt)
				has = true
			}
			if !has || ex < claim {
				broken++
				firstLine := strings.Split(bodyText, nl)[0]
				fmt.Printf("BROKEN %s sec=%d excerptB=%d claimB=%d need=%d%s", name, i, ex, claim, claim-ex, nl)
				fmt.Printf("  heading: %s%s", s.heading, nl)
				fmt.Printf("  firstline(%d): %s%s", len(firstLine), firstLine, nl)
			}
		}
	}
	fmt.Printf("AUDIT entriesOverCap=%d brokenSections=%d%s", total, broken, nl)
}
