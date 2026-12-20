// Command demo runs all five deterministic negative-control witnesses alongside
// the four verified Risk Engine architectures (mutex, packed-cas, channel-writer,
// batched-writer). Every negative control stays clean under `go test -race`
// while breaching the risk limit.
package main

import (
	"fmt"
	"os"

	"example.com/verified-risk-engine/risk"
)

func main() {
	scenarios := []struct {
		title   string
		bugKind string
		run     func(string) risk.WitnessResult
	}{
		{"1. Split-Atomic Submit (InitPos=90, Limit=100, 2x Buy 8)", "bug-split-atomic", risk.RunSplitAtomicWitness},
		{"2. Torn Multi-Field Fill (InitPos=90, Open Buy 8 filling + Buy 8)", "bug-split-atomic", risk.RunTornFillWitness},
		{"3. Naive Netting (Limit=100, Buy 80 + Sell 80 + Buy 80; Sell rests)", "bug-naive-netting", risk.RunNaiveNettingWitness},
		{"4. Early Cancel Release (Limit=100, Buy 80 -> ReqCancel -> Buy 80; Fill races)", "bug-early-cancel", risk.RunEarlyCancelWitness},
		{"5. Reordered CancelAck/Fill (CancelAck(40) overtakes PartialFill(40))", "bug-reorder-cancel-fill", risk.RunReorderCancelFillWitness},
	}

	fmt.Println("Pre-Trade Position-Limit Gate — Deterministic Witness Matrix")
	fmt.Println("All five negative controls pass `go test -race` yet breach true position limits.")
	fmt.Println()

	for _, sc := range scenarios {
		fmt.Println(sc.title)
		fmt.Printf("  %-24s %8s %8s %10s %8s   %s\n",
			"engine", "exchPos", "engPos", "worstLong", "limit", "verdict")

		kinds := append([]string{sc.bugKind}, risk.SafeKinds...)
		for _, k := range kinds {
			r := sc.run(k)
			verdict := "OK"
			if r.LimitBreach {
				verdict = "BREACH"
			}
			fmt.Printf("  %-24s %8d %8d %10d %8d   %s\n",
				k, r.ExchPos, r.Snap.Pos, r.Snap.WorstLong, r.Limit, verdict)

			wantBreach := (k == sc.bugKind)
			if r.LimitBreach != wantBreach {
				fmt.Fprintf(os.Stderr, "unexpected verdict for %s in %s\n", k, sc.title)
				os.Exit(1)
			}
		}
		fmt.Println()
	}
}
