# Graduate compensation correction — 1.2.54

The 2569 first-term TA request forms state graduate-special compensation as up to 4,000 baht/person/month. The monthly rate is multiplied by the course term months and bounded by the existing configured term cap. The term allowance and monthly rate are separate API fields. Unissued monthly amounts cannot exceed the monthly rate; issued amounts and their frozen ledger basis stay unchanged.

Graduate helping-teach uses actual class windows within the declared shared lecture/lab weekly cap, rather than a fixed one-hour attendance slice. Preparation and other declared duties appear in estimates; actual payment still requires approved work logs and remains subject to daily and course budget limits. Existing eligibility thresholds are unchanged.

The request notice displays the monthly rate and term commitment separately. For a 16,200 special pool and one graduate with a 12,000 term allowance, the remainder is 4,200.

Deploy backend and frontend together via Git. No migration or retrospective payment rewrite is included. Keep prior issued documents and recovery stashes.
