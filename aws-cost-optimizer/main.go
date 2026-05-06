package main

import (
	"fmt"
	"log"
	"os"
	"sort"
	"strings"

	"github.com/LuizCFdosSantos/goframe/dataframe"
	goio "github.com/LuizCFdosSantos/goframe/io"
	"github.com/LuizCFdosSantos/goframe/ops"
	"github.com/LuizCFdosSantos/goframe/types"
)

// InstanceUsage aggregates usage stats for an EC2 instance type in a region.
type InstanceUsage struct {
	InstanceType string
	Region       string
	TotalHours   float64
	TotalCost    float64
	AvgHourly    float64
}

// RIOption describes a Reserved Instance pricing scenario.
type RIOption struct {
	InstanceType   string
	Region         string
	Term           int // years
	UpfrontCost    float64
	HourlyRate     float64
	OnDemandHourly float64
}

// BreakEven returns the hours needed for the RI to pay for itself.
func (r RIOption) BreakEven() float64 {
	savingsPerHour := r.OnDemandHourly - r.HourlyRate
	if savingsPerHour <= 0 {
		return -1
	}
	return r.UpfrontCost / savingsPerHour
}

// AnnualSavings returns the net savings over the RI term given actual usage hours per year.
func (r RIOption) AnnualSavings(actualHoursPerYear float64) float64 {
	termYears := float64(r.Term)
	totalRICost := r.UpfrontCost + r.HourlyRate*actualHoursPerYear*termYears
	totalODCost := r.OnDemandHourly * actualHoursPerYear * termYears
	return totalODCost - totalRICost
}

var requiredCURColumns = []string{
	"line_item_line_item_type",
	"line_item_product_code",
	"line_item_usage_type",
	"line_item_usage_start_date",
	"line_item_usage_amount",
	"line_item_unblended_cost",
	"product_instance_type",
	"product_region",
}

func loadCUR(path string) (*dataframe.DataFrame, error) {
	df, err := goio.ReadCSVFile(path, &goio.ReadCSVOptions{
		HasHeader:  true,
		InferTypes: true,
		NullValues: map[string]bool{"": true, "N/A": true},
	})
	if err != nil {
		return nil, fmt.Errorf("loading CUR: %w", err)
	}
	for _, col := range requiredCURColumns {
		if !df.HasColumn(col) {
			return nil, fmt.Errorf("%q does not look like a CUR file: missing column %q", path, col)
		}
	}
	r, c := df.Shape()
	fmt.Printf("Loaded CUR: %d rows, %d columns\n", r, c)
	return df, nil
}

func filterOnDemand(df *dataframe.DataFrame) (*dataframe.DataFrame, error) {
	onDemand, err := df.Query(func(row map[string]types.Value) bool {
		lineType, _ := row["line_item_line_item_type"].AsString()
		return lineType == "Usage"
	})
	if err != nil {
		return nil, err
	}

	return onDemand.Query(func(row map[string]types.Value) bool {
		product, _ := row["line_item_product_code"].AsString()
		return product == "AmazonEC2" || product == "AmazonECS"
	})
}

func spendByHour(df *dataframe.DataFrame) (map[string]float64, error) {
	hourlySpend := make(map[string]float64)
	rows, _ := df.Shape()
	costCol := df.MustCol("line_item_unblended_cost")
	hourCol := df.MustCol("line_item_usage_start_date")

	for i := 0; i < rows; i++ {
		costVal := costCol.ILoc(i)
		if costVal.IsNull() {
			continue
		}
		cost, err := costVal.ToFloat64()
		if err != nil {
			continue
		}
		ts, isTime := hourCol.ILoc(i).AsDateTime()
		if !isTime {
			continue
		}
		bucket := ts.Format("2006-01-02T15")
		hourlySpend[bucket] += cost
	}
	return hourlySpend, nil
}

// SavingsPlanRecommendation returns the p10 commitment and projected annual savings.
func SavingsPlanRecommendation(
	hourlySpend map[string]float64,
	discountRate float64,
	percentile float64,
) (commitment float64, annualSavings float64) {
	points := make([]float64, 0, len(hourlySpend))
	for _, v := range hourlySpend {
		points = append(points, v)
	}
	sort.Float64s(points)

	idx := int(float64(len(points)) * percentile)
	if idx >= len(points) {
		idx = len(points) - 1
	}
	commitment = points[idx]

	var totalCovered float64
	for _, v := range hourlySpend {
		covered := v
		if covered > commitment {
			covered = commitment
		}
		totalCovered += covered
	}
	annualScale := 8760.0 / float64(len(points))
	annualSavings = totalCovered * discountRate * annualScale
	return
}

func findRICandidates(df *dataframe.DataFrame, minHours float64) ([]InstanceUsage, error) {
	ec2, err := df.Query(func(row map[string]types.Value) bool {
		product, _ := row["line_item_product_code"].AsString()
		usageType, _ := row["line_item_usage_type"].AsString()
		return product == "AmazonEC2" && strings.Contains(usageType, "BoxUsage")
	})
	if err != nil {
		return nil, err
	}

	type key struct{ InstanceType, Region string }
	usage := make(map[key]*InstanceUsage)
	rows, _ := ec2.Shape()

	for i := 0; i < rows; i++ {
		inst, _ := ec2.MustCol("product_instance_type").ILoc(i).AsString()
		region, _ := ec2.MustCol("product_region").ILoc(i).AsString()
		amount, _ := ec2.MustCol("line_item_usage_amount").ILoc(i).ToFloat64()
		cost, _ := ec2.MustCol("line_item_unblended_cost").ILoc(i).ToFloat64()
		k := key{inst, region}
		if _, ok := usage[k]; !ok {
			usage[k] = &InstanceUsage{InstanceType: inst, Region: region}
		}
		usage[k].TotalHours += amount
		usage[k].TotalCost += cost
	}

	var candidates []InstanceUsage
	for _, u := range usage {
		if u.TotalHours >= minHours {
			u.AvgHourly = u.TotalCost / u.TotalHours
			candidates = append(candidates, *u)
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].TotalCost > candidates[j].TotalCost
	})
	return candidates, nil
}

func buildReport(candidates []InstanceUsage) (*dataframe.DataFrame, error) {
	instanceTypes := make([]string, len(candidates))
	regions := make([]string, len(candidates))
	totalHours := make([]float64, len(candidates))
	totalCosts := make([]float64, len(candidates))
	breakEvens := make([]float64, len(candidates))
	annualSavings := make([]float64, len(candidates))
	recommended := make([]string, len(candidates))

	for i, c := range candidates {
		instanceTypes[i] = c.InstanceType
		regions[i] = c.Region
		totalHours[i] = c.TotalHours
		totalCosts[i] = c.TotalCost

		// All Upfront 1-year RI: ~38% discount paid entirely upfront, $0/hr after.
		// upfront = 62% of the annual on-demand cost; riHourly = 0.
		onDemandHourly := c.AvgHourly
		upfront := onDemandHourly * 8760 * 0.62

		ri := RIOption{
			InstanceType:   c.InstanceType,
			Region:         c.Region,
			Term:           1,
			UpfrontCost:    upfront,
			HourlyRate:     0,
			OnDemandHourly: onDemandHourly,
		}

		annualHours := c.TotalHours
		breakEvens[i] = ri.BreakEven()
		annualSavings[i] = ri.AnnualSavings(annualHours)

		switch {
		case c.TotalHours >= 7300: // ~83% of 8760 hours/year
			recommended[i] = "All Upfront RI (1yr)"
		case c.TotalHours >= 4380: // ~50%
			recommended[i] = "Compute Savings Plan"
		default:
			recommended[i] = "On-Demand (low utilization)"
		}
	}

	return dataframe.FromMap(map[string]interface{}{
		"instance_type":      instanceTypes,
		"region":             regions,
		"usage_hours_3mo":    totalHours,
		"cost_3mo":           totalCosts,
		"break_even_hours":   breakEvens,
		"est_annual_savings": annualSavings,
		"recommendation":     recommended,
	}, []string{
		"instance_type", "region", "usage_hours_3mo",
		"cost_3mo", "break_even_hours", "est_annual_savings", "recommendation",
	})
}

func run(curPath string) error {
	// Support loading multiple monthly CUR files via glob-style args
	var dfs []*dataframe.DataFrame
	for _, p := range strings.Split(curPath, ",") {
		p = strings.TrimSpace(p)
		df, err := loadCUR(p)
		if err != nil {
			return err
		}
		dfs = append(dfs, df)
	}

	var combined *dataframe.DataFrame
	if len(dfs) == 1 {
		combined = dfs[0]
	} else {
		c, err := ops.Concat(dfs, false)
		if err != nil {
			return fmt.Errorf("concatenating CUR files: %w", err)
		}
		combined = c
	}

	onDemand, err := filterOnDemand(combined)
	if err != nil {
		return fmt.Errorf("filtering on-demand: %w", err)
	}
	r, _ := onDemand.Shape()
	fmt.Printf("On-demand eligible: %d rows\n\n", r)

	// --- Compute Savings Plan recommendation ---
	hourly, err := spendByHour(onDemand)
	if err != nil {
		return err
	}

	commitment, annualSavings := SavingsPlanRecommendation(hourly, 0.20, 0.10)
	fmt.Printf("Compute Savings Plan: $%.2f/hr commitment\n", commitment)
	fmt.Printf("Projected annual savings: $%.2f\n\n", annualSavings)

	// --- RI candidate analysis ---
	// 613 hours ≈ 85% of a 30-day month; use as minimum threshold
	candidates, err := findRICandidates(onDemand, 613)
	if err != nil {
		return fmt.Errorf("finding RI candidates: %w", err)
	}

	if len(candidates) == 0 {
		fmt.Println("No RI candidates found above the utilization threshold.")
		return nil
	}

	top := candidates[0]
	topRI := RIOption{
		InstanceType:   top.InstanceType,
		Region:         top.Region,
		Term:           1,
		UpfrontCost:    top.AvgHourly * 8760 * 0.62,
		HourlyRate:     0,
		OnDemandHourly: top.AvgHourly,
	}
	fmt.Printf("Top RI opportunity: %s in %s\n", top.InstanceType, top.Region)
	fmt.Printf("Break-even: %.0f hours | Annual savings: $%.2f\n\n",
		topRI.BreakEven(), topRI.AnnualSavings(top.TotalHours))

	// --- Build and export report ---
	report, err := buildReport(candidates)
	if err != nil {
		return fmt.Errorf("building report: %w", err)
	}

	sorted, err := report.SortBy("est_annual_savings", false)
	if err != nil {
		return fmt.Errorf("sorting report: %w", err)
	}

	if err := goio.WriteCSVFile(sorted, "ri-recommendations.csv", nil); err != nil {
		return fmt.Errorf("writing CSV: %w", err)
	}
	fmt.Println("Report written to ri-recommendations.csv")
	return nil
}

func main() {
	curPath := "sample-cur.csv"
	if len(os.Args) > 1 {
		curPath = os.Args[1]
	}
	if err := run(curPath); err != nil {
		log.Fatalf("error: %v", err)
	}
}
