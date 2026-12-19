// Command demo reports a deterministic safety violation and the three controls.
package main

import (
	"example.com/verified-risk-engine/risk"
	"fmt"
	"os"
)

func main() {
	fmt.Println("Position 90 | Limit 100 | Two buy requests of 8 lots each")
	fmt.Println("Only naive pauses after both requests pass the check.")
	fmt.Printf("%-10s %10s %10s %10s   %s\n", "gate", "accepted", "reserved", "exposure", "bound")
	for _, k := range []string{risk.Naive, risk.Mutex, risk.CAS, risk.Writer} {
		a, r := risk.Witness(k)
		label := "OK"
		if 90+r > 100 {
			label = "BREACH"
		}
		fmt.Printf("%-10s %10d %10d %10d   %s\n", k, a, r, 90+r, label)
		want := 1
		if k == risk.Naive {
			want = 2
		}
		if a != want || r != int64(8*want) {
			os.Exit(1)
		}
	}
	fmt.Println("Exposure = position + open buy reservations. No fills were simulated.")
}
