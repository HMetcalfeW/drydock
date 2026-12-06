# The budget action: the automatic stop at 100 percent actual.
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

run "the_action_attaches_the_stop_to_the_invoke_role" {
  command = plan

  assert {
    condition     = aws_budgets_budget_action.stop.action_type == "APPLY_IAM_POLICY" && aws_budgets_budget_action.stop.approval_model == "AUTOMATIC"
    error_message = "an automatic IAM-policy action"
  }

  assert {
    condition     = aws_budgets_budget_action.stop.notification_type == "ACTUAL"
    error_message = "triggered by actual spend"
  }

  assert {
    condition     = aws_budgets_budget_action.stop.action_threshold[0].action_threshold_type == "PERCENTAGE" && aws_budgets_budget_action.stop.action_threshold[0].action_threshold_value == 100
    error_message = "at 100 percent"
  }

  assert {
    condition     = aws_budgets_budget_action.stop.definition[0].iam_action_definition[0].policy_arn == "arn:aws:iam::${var.aws_account_id}:policy/drydock-bedrock-stop"
    error_message = "the policy is the stop policy"
  }

  assert {
    condition     = toset(aws_budgets_budget_action.stop.definition[0].iam_action_definition[0].roles) == toset(["drydock-bedrock-invoke"])
    error_message = "the only role is the invoke role"
  }

  assert {
    condition     = aws_budgets_budget_action.stop.execution_role_arn == "arn:aws:iam::${var.aws_account_id}:role/drydock-budget-action"
    error_message = "the execution role is the budget action role"
  }

  assert {
    condition     = aws_budgets_budget_action.stop.budget_name == "drydock-bedrock"
    error_message = "the action belongs to the drydock-bedrock budget"
  }

  assert {
    condition     = aws_budgets_budget_action.stop.tags.drydock == "true"
    error_message = "the action carries the drydock=true tag"
  }
}
