# The stop policy and what lets the budget action use it.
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

run "the_stop_is_a_deny_on_invoke" {
  command = plan

  assert {
    condition     = aws_iam_policy.stop.name == "drydock-bedrock-stop" && aws_iam_policy.stop.tags.drydock == "true"
    error_message = "the stop policy is named drydock-bedrock-stop and tagged"
  }

  assert {
    condition     = length(jsondecode(aws_iam_policy.stop.policy).Statement) == 1
    error_message = "one statement"
  }

  assert {
    condition     = jsondecode(aws_iam_policy.stop.policy).Statement[0].Effect == "Deny"
    error_message = "the stop is a Deny"
  }

  assert {
    condition     = jsondecode(aws_iam_policy.stop.policy).Statement[0].Action == "bedrock:InvokeModel*"
    error_message = "the stop denies bedrock:InvokeModel*"
  }

  assert {
    condition     = jsondecode(aws_iam_policy.stop.policy).Statement[0].Resource == "*"
    error_message = "the stop denies on every resource"
  }
}

run "the_budget_action_may_only_attach_and_detach_the_stop" {
  command = plan

  assert {
    condition     = aws_iam_policy.budget_action.name == "drydock-budget-action" && aws_iam_policy.budget_action.tags.drydock == "true"
    error_message = "the budget action policy is named drydock-budget-action and tagged"
  }

  assert {
    condition     = length(jsondecode(aws_iam_policy.budget_action.policy).Statement) == 1
    error_message = "one statement"
  }

  assert {
    condition     = toset(jsondecode(aws_iam_policy.budget_action.policy).Statement[0].Action) == toset(["iam:AttachRolePolicy", "iam:DetachRolePolicy"])
    error_message = "exactly attach and detach"
  }

  assert {
    condition     = jsondecode(aws_iam_policy.budget_action.policy).Statement[0].Resource == "arn:aws:iam::${var.aws_account_id}:role/drydock-bedrock-invoke"
    error_message = "only on the invoke role"
  }

  assert {
    condition     = jsondecode(aws_iam_policy.budget_action.policy).Statement[0].Condition.ArnEquals["iam:PolicyARN"] == "arn:aws:iam::${var.aws_account_id}:policy/drydock-bedrock-stop"
    error_message = "only for the stop policy"
  }

  assert {
    condition     = jsondecode(aws_iam_policy.budget_action.policy).Statement[0].Effect == "Allow"
    error_message = "an Allow"
  }
}
