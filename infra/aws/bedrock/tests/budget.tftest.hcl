# The budget and its notifications.
mock_provider "aws" {
  # The mock invents computed values, and the provider validates ARNs, so give the ARNs a valid shape.
  mock_resource "aws_iam_policy" {
    defaults = {
      arn = "arn:aws:iam::111122223333:policy/mock"
    }
  }
  mock_resource "aws_iam_role" {
    defaults = {
      arn = "arn:aws:iam::111122223333:role/mock"
    }
  }
}

run "the_default_cap_is_25_a_month" {
  command = plan

  assert {
    condition     = aws_budgets_budget.bedrock.limit_amount == "25.0" && aws_budgets_budget.bedrock.limit_unit == "USD"
    error_message = "the limit is 25 USD while monthly_cap_usd is unset"
  }

  assert {
    condition     = aws_budgets_budget.bedrock.time_unit == "MONTHLY" && aws_budgets_budget.bedrock.budget_type == "COST"
    error_message = "a monthly cost budget"
  }

  assert {
    condition     = aws_budgets_budget.bedrock.name == "drydock-bedrock" && aws_budgets_budget.bedrock.tags.drydock == "true"
    error_message = "the budget is named drydock-bedrock and tagged"
  }
}

run "a_given_cap_is_used" {
  command = plan

  variables {
    monthly_cap_usd = 40
  }

  assert {
    condition     = aws_budgets_budget.bedrock.limit_amount == "40.0"
    error_message = "the limit is the given number"
  }
}

run "four_notifications_go_to_the_given_address" {
  command = plan

  assert {
    condition     = length(aws_budgets_budget.bedrock.notification) == 4
    error_message = "four notifications"
  }

  assert {
    condition = toset([
      for n in aws_budgets_budget.bedrock.notification : "${n.notification_type}:${n.threshold}"
    ]) == toset(["ACTUAL:50", "ACTUAL:80", "ACTUAL:100", "FORECASTED:100"])
    error_message = "50, 80 and 100 percent actual, and 100 percent forecast"
  }

  assert {
    condition = alltrue([
      for n in aws_budgets_budget.bedrock.notification :
      n.comparison_operator == "GREATER_THAN" && n.threshold_type == "PERCENTAGE" && toset(n.subscriber_email_addresses) == toset([var.budget_email])
    ])
    error_message = "every notification is a percentage threshold to the given address and nobody else"
  }
}

run "a_zero_cap_is_refused" {
  command = plan

  variables {
    monthly_cap_usd = 0
  }

  expect_failures = [var.monthly_cap_usd]
}

run "a_negative_cap_is_refused" {
  command = plan

  variables {
    monthly_cap_usd = -5
  }

  expect_failures = [var.monthly_cap_usd]
}

run "an_email_without_an_at_sign_is_refused" {
  command = plan

  variables {
    budget_email = "not-an-address"
  }

  expect_failures = [var.budget_email]
}

run "a_decimal_cap_keeps_its_decimal" {
  command = plan

  variables {
    monthly_cap_usd = 12.5
  }

  assert {
    condition     = aws_budgets_budget.bedrock.limit_amount == "12.5"
    error_message = "one decimal place is kept"
  }
}

run "two_decimals_are_refused" {
  command = plan

  variables {
    monthly_cap_usd = 12.55
  }

  expect_failures = [var.monthly_cap_usd]
}
