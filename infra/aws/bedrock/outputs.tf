output "invoke_role_arn" {
  description = "ARN of the role whose session credentials go into the bedrock-credentials Secret; the drydock-invoke CLI profile assumes it."
  value       = aws_iam_role.invoke.arn
}

output "budget_name" {
  description = "Name of the monthly budget, for the Billing and Budgets consoles."
  value       = aws_budgets_budget.bedrock.name
}
