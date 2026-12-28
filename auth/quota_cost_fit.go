package auth

import (
	"math"

	"github.com/codex2api/database"
)

// Fit per-class prices on the last few aligned intervals. A row containing
// any other class is excluded in full so its consumption cannot be silently
// attributed to the current mixture. Normalize each row per attempt to avoid
// overweighting long intervals. No fitted value is returned on rank loss,
// ill-conditioning or non-convergence.
func fitQuotaMixture(rows []quotaSample, classes []quotaCount) []float64 {
	n := len(classes)
	if n < 2 || n > quotaMixLimit || len(rows) < n {
		return nil
	}
	index := make(map[database.QuotaClass]int, n)
	for j, c := range classes {
		index[c.Class] = j
	}
	gram := make([][]float64, n)
	for j := range gram {
		gram[j] = make([]float64, n)
	}
	rhs := make([]float64, n)
	x := make([]float64, n)
	samples := 0
next:
	for _, row := range rows {
		clear(x)
		total := 0.0
		for _, c := range row.Counts {
			j, ok := index[c.Class]
			if !ok {
				continue next
			}
			x[j] = float64(c.N)
			total += x[j]
		}
		if total <= 0 {
			continue
		}
		samples++
		for j := range x {
			x[j] /= total
		}
		for j := range x {
			rhs[j] += x[j] * row.DeltaPP / total
			for k := range x {
				gram[j][k] += x[j] * x[k]
			}
		}
	}
	if samples < n || !quotaIndependent(gram) {
		return nil
	}
	// Cyclic coordinate descent with exact scalar minimization and
	// projection onto nonnegative prices at each coordinate.
	costs := make([]float64, n)
	for range 512 {
		change, magnitude := 0.0, 0.0
		for j := range costs {
			v := rhs[j]
			for k, amount := range costs {
				if k != j {
					v -= gram[j][k] * amount
				}
			}
			cost := max(0, v/gram[j][j])
			change = max(change, math.Abs(cost-costs[j]))
			magnitude = max(magnitude, cost)
			costs[j] = cost
		}
		if change <= 1e-10*magnitude {
			return costs
		}
	}
	return nil
}

// A positive Cholesky pivot relative to each column's squared norm is
// required. Proportional counts provide no class-specific evidence.
func quotaIndependent(gram [][]float64) bool {
	l := make([][]float64, len(gram))
	for i := range l {
		l[i] = make([]float64, i+1)
		for j := 0; j <= i; j++ {
			v := gram[i][j]
			for k := 0; k < j; k++ {
				v -= l[i][k] * l[j][k]
			}
			if i == j {
				if v <= 1e-6*gram[i][i] {
					return false
				}
				l[i][i] = math.Sqrt(v)
			} else {
				l[i][j] = v / l[j][j]
			}
		}
	}
	return true
}
