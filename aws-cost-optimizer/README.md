# AWS Cost Optimizer

A Go tool that parses AWS Cost and Usage Reports (CUR) to recommend Compute Savings Plan commitments and identify Reserved Instance candidates.

Built with [goframe](https://github.com/LuizCFdosSantos/goframe) v0.0.2, a pandas-inspired DataFrame library for Go.

## What it does

1. **Loads** one or more CUR CSV files and filters to on-demand EC2/ECS usage rows
2. **Recommends a Savings Plan commitment** at the 10th percentile of hourly spend
3. **Identifies RI candidates** — instance types with ≥613 hours in the period (~85% of a 30-day month)
4. **Exports** a ranked report to `ri-recommendations.csv` with break-even hours and estimated annual savings

## Requirements

- Go 1.21+

## Setup

```bash
go mod download
```

## Running

A sample CUR file (`sample-cur.csv`) is included in the repository with 7,300 hours of synthetic EC2 usage across three instance types, which is enough to trigger all recommendation paths.

```bash
# Run against the included sample
go run . sample-cur.csv

# Run against your own CUR file
go run . path/to/your-cur.csv

# Combine multiple monthly CUR files (comma-separated)
go run . "jan.csv, feb.csv, mar.csv"
```

The tool validates that the input file has the required CUR columns and exits with a clear error if it does not.

### Sample output

```
Loaded CUR: 21,905 rows, 9 columns
On-demand eligible: 21,903 rows

Compute Savings Plan: $1.38/hr commitment
Projected annual savings: $2,410.75

Top RI opportunity: c5.4xlarge in us-west-2
Break-even: 5,431 hours | Annual savings: $1,270.78

Report written to ri-recommendations.csv
```

## CUR columns required

Your CUR file must include these columns (standard AWS export):

| Column | Purpose |
|--------|---------|
| `line_item_line_item_type` | Filters out fees and taxes — only `Usage` rows are analysed |
| `line_item_product_code` | Filters to EC2 (`AmazonEC2`) and ECS (`AmazonECS`) |
| `line_item_usage_type` | Identifies running instances via the `BoxUsage` prefix |
| `line_item_usage_start_date` | RFC3339 timestamp used to bucket costs by hour |
| `line_item_usage_amount` | Hours consumed per line item |
| `line_item_unblended_cost` | Actual cost paid, used for all spend calculations |
| `product_instance_type` | EC2 instance type (e.g. `m5.xlarge`) |
| `product_region` | AWS region (e.g. `us-east-1`) |

## Calculations

### Compute Savings Plan

A Savings Plan is a commitment to spend a fixed amount per hour in exchange for a discount on whatever you run. The challenge is choosing the right commitment level: too high and you waste money on unused commitment; too low and you leave savings on the table.

**Step 1 — build the hourly spend distribution.**
Every CUR line item has a timestamp. The tool truncates it to the hour and sums costs within that bucket, producing a list of hourly spend values:

```
hour bucket → total spend
2024-01-01T00 → $1.38
2024-01-01T01 → $1.38
...
```

**Step 2 — pick the 10th percentile as the commitment.**
The p10 is the spend level you were at or above 90% of the time. It represents your consistent baseline — the amount you can safely commit to without risking over-commitment during quiet periods.

```
commitment = p10(all hourly spend values)

Example: with $1.38/hr as p10 → commit $1.38/hr
```

**Step 3 — project annual savings.**
For every hour in the sample, the tool counts how much of the spend falls under the commitment (that portion gets the discount). It then scales from the sample size to a full year:

```
covered    = min(actual_hourly_spend, commitment)   ← per hour
savings    = sum(covered) × discount_rate × (8760 / sample_hours)

Example: discount_rate = 20%, sample = 7,300 hours
→ projected annual savings = $2,410.75
```

---

### Reserved Instance break-even

A Reserved Instance (RI) requires paying upfront in exchange for zero hourly charges for the term. The question is: how many hours do you need to run the instance before the upfront cost is fully recovered?

The tool models a **1-year All Upfront RI at 38% off on-demand**, which means you pay 62% of what 8,760 hours of on-demand would cost, all at once, and then pay $0/hr for the rest of the year.

**Step 1 — calculate the upfront cost.**

```
upfront = on_demand_hourly × 8760 hours × 0.62

Example (c5.4xlarge at $0.68/hr):
upfront = $0.68 × 8,760 × 0.62 = $3,692.74
```

**Step 2 — find the break-even point.**
Since ri_hourly = $0, every hour you run the instance saves you exactly the on-demand rate. Break-even is simply how many hours it takes to earn back the upfront payment:

```
break_even_hours = upfront / on_demand_hourly
                 = (on_demand_hourly × 8760 × 0.62) / on_demand_hourly
                 = 8760 × 0.62
                 ≈ 5,431 hours  (~62% of a year, or ~15 hrs/day)
```

This number is the same for every instance type — it only depends on the discount rate, not the price.

**Step 3 — calculate annual net savings.**
How much do you actually save given your real usage?

```
annual_savings = on_demand_cost_for_actual_hours − upfront
               = (on_demand_hourly × actual_hours) − upfront

Example (c5.4xlarge, 7,300 actual hours):
on_demand_cost = $0.68 × 7,300 = $4,964.00
upfront        = $3,692.74
annual_savings = $4,964.00 − $3,692.74 = $1,271.26
```

If `actual_hours < break_even_hours`, the result is negative — the RI was not worth it for that usage level.

---

### RI candidate selection

Only EC2 `BoxUsage` rows are considered — this excludes Spot, Reserved, and Dedicated usage, which are already discounted or separately contracted. Instances are grouped by `(instance_type, region)` and ranked by total cost. A group must exceed the minimum hours threshold (default **613 hrs ≈ 85% of a 30-day month**) to appear in the report.

## Output: ri-recommendations.csv

Rows are sorted by `est_annual_savings` descending.

| Column | Description |
|--------|-------------|
| `instance_type` | EC2 instance type |
| `region` | AWS region |
| `usage_hours_3mo` | Total hours observed in the input period |
| `cost_3mo` | Total on-demand cost in the input period |
| `break_even_hours` | Hours of usage needed to recover the RI upfront cost |
| `est_annual_savings` | Net savings over one year vs staying on-demand |
| `recommendation` | Action to take (see table below) |

## Recommendation thresholds

| Hours in period | Recommendation | Rationale |
|-----------------|---------------|-----------|
| ≥ 7,300 hrs | All Upfront RI (1yr) | Running >83% of the year — commit fully |
| ≥ 4,380 hrs | Compute Savings Plan | Running >50% of the year — flexible commitment |
| < 4,380 hrs | On-Demand (low utilization) | Not enough usage to justify commitment |

## Related article

[AWS Cost Optimization in Go with goframe](https://luizsantos.netlify.app/blog-savings-plans-go-goframe)
