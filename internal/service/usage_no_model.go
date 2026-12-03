package service

// UsageNoModel is what a usage row carries in model_requested and model_used
// when the gateway rejected the request before it knew the model: failed
// authentication, a forbidden key, a rate limit, an unroutable path. The row
// keeps the failure visible in the usage log and in the request and error
// totals; it names no model, so every per-model aggregation leaves it out.
const UsageNoModel = "-"
