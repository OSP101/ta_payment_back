# Graduate compensation correction — 1.2.54

The 2569 first-term TA request forms state graduate-special compensation as up to 4,000 baht/person/month. The monthly rate is multiplied by the course term months and bounded by the existing configured term cap. The term allowance and monthly rate are separate API fields. Unissued monthly amounts cannot exceed the monthly rate; issued amounts and their frozen ledger basis stay unchanged.

Graduate helping-teach uses actual class windows within the declared shared lecture/lab weekly cap, rather than a fixed one-hour attendance slice. Preparation and other declared duties appear in estimates; actual payment still requires approved work logs and remains subject to daily and course budget limits. Existing eligibility thresholds are unchanged.

The request notice displays the monthly rate and term commitment separately. For a 16,200 special pool and one graduate with a 12,000 term allowance, the remainder is 4,200.

Deploy backend and frontend together via Git. No migration or retrospective payment rewrite is included. Keep prior issued documents and recovery stashes.

## Special-track eligibility — 1.2.55

The requester confirmed on 2026-12-26 that the ten-hour minimum is summed
over only special sections assigned to the same graduate TA in the course,
not each section individually and not including regular hours. The overall
twenty-hour weekly maximum remains. Regular 14 + special 6 is ineligible;
regular 10 + special 10 and special 4 + special 6 satisfy the workload rules.
The previous 22,400-baht estimate for the 14+6 example describes the monetary
formula only: that workload can no longer be submitted for the monthly allowance.
No additional declared hours are fabricated by the planner to meet the minimum.
