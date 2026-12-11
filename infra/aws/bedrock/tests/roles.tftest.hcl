# The two roles: names, boundary, tag, session limit and trust.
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

run "invoke_role" {
  command = plan

  assert {
    condition     = aws_iam_role.invoke.name == "drydock-bedrock-invoke"
    error_message = "the invoke role is named drydock-bedrock-invoke"
  }

  assert {
    condition     = aws_iam_role.invoke.permissions_boundary == "arn:aws:iam::${var.aws_account_id}:policy/DrydockBoundary"
    error_message = "the invoke role carries the DrydockBoundary boundary"
  }

  assert {
    condition     = aws_iam_role.invoke.tags.drydock == "true"
    error_message = "the invoke role carries the drydock=true tag"
  }

  assert {
    condition     = aws_iam_role.invoke.max_session_duration == 3600
    error_message = "the invoke role's session limit is 3600 seconds"
  }

  assert {
    condition     = aws_iam_role.invoke.force_detach_policies
    error_message = "a destroy detaches the stop policy the budget action attached"
  }

  assert {
    condition     = jsondecode(aws_iam_role.invoke.assume_role_policy).Statement[0].Principal.AWS == "arn:aws:iam::${var.aws_account_id}:root"
    error_message = "the trust is this account"
  }

  assert {
    condition     = length(jsondecode(aws_iam_role.invoke.assume_role_policy).Statement) == 1 && jsondecode(aws_iam_role.invoke.assume_role_policy).Statement[0].Action == "sts:AssumeRole"
    error_message = "one statement, sts:AssumeRole only"
  }

  assert {
    condition     = toset(jsondecode(aws_iam_role.invoke.assume_role_policy).Statement[0].Condition.ArnLike["aws:PrincipalArn"]) == toset(var.invoke_trusted_principals)
    error_message = "the trust is narrowed by aws:PrincipalArn to exactly the given principals"
  }
}

run "budget_action_role" {
  command = plan

  assert {
    condition     = aws_iam_role.budget_action.name == "drydock-budget-action"
    error_message = "the budget action role is named drydock-budget-action"
  }

  assert {
    condition     = aws_iam_role.budget_action.permissions_boundary == "arn:aws:iam::${var.aws_account_id}:policy/DrydockBoundary"
    error_message = "the budget action role carries the same boundary"
  }

  assert {
    condition     = aws_iam_role.budget_action.tags.drydock == "true"
    error_message = "the budget action role carries the drydock=true tag"
  }

  assert {
    condition     = jsondecode(aws_iam_role.budget_action.assume_role_policy).Statement[0].Principal == { Service = "budgets.amazonaws.com" }
    error_message = "only AWS Budgets may assume the budget action role"
  }

  assert {
    condition     = jsondecode(aws_iam_role.budget_action.assume_role_policy).Statement[0].Condition.StringEquals["aws:SourceAccount"] == var.aws_account_id
    error_message = "the trust is limited to this account through aws:SourceAccount"
  }

  assert {
    condition     = jsondecode(aws_iam_role.budget_action.assume_role_policy).Statement[0].Condition.ArnLike["aws:SourceArn"] == ["arn:aws:budgets::${var.aws_account_id}:budget/drydock-bedrock", "arn:aws:budgets::${var.aws_account_id}:budget/drydock-bedrock/action/*"]
    error_message = "the trust is limited to the drydock-bedrock budget and its actions through aws:SourceArn"
  }
}

run "a_role_pattern_is_accepted" {
  command = plan

  variables {
    invoke_trusted_principals = [
      "arn:aws:iam::111122223333:role/drydock-*",
      "arn:aws:iam::111122223333:role/aws-reserved/sso.amazonaws.com/AWSReservedSSO_Example_*",
    ]
  }

  assert {
    condition     = length(jsondecode(aws_iam_role.invoke.assume_role_policy).Statement[0].Condition.ArnLike["aws:PrincipalArn"]) == 2
    error_message = "both patterns reach the trust policy"
  }
}

run "no_trusted_principal_is_refused" {
  command = plan

  variables {
    invoke_trusted_principals = []
  }

  expect_failures = [var.invoke_trusted_principals]
}

run "a_bare_star_is_refused" {
  command = plan

  variables {
    invoke_trusted_principals = ["*"]
  }

  expect_failures = [var.invoke_trusted_principals]
}

run "a_name_that_starts_with_a_wildcard_is_refused" {
  command = plan

  variables {
    invoke_trusted_principals = ["arn:aws:iam::111122223333:role/*"]
  }

  expect_failures = [var.invoke_trusted_principals]
}

run "a_name_that_starts_with_a_wildcard_after_other_text_is_refused" {
  command = plan

  variables {
    invoke_trusted_principals = ["arn:aws:iam::111122223333:role/*-admin"]
  }

  expect_failures = [var.invoke_trusted_principals]
}

run "a_wildcard_name_under_a_path_is_refused" {
  command = plan

  variables {
    invoke_trusted_principals = ["arn:aws:iam::111122223333:role/some/path/*"]
  }

  expect_failures = [var.invoke_trusted_principals]
}

run "a_user_is_refused" {
  command = plan

  variables {
    invoke_trusted_principals = ["arn:aws:iam::111122223333:user/example"]
  }

  expect_failures = [var.invoke_trusted_principals]
}

run "another_account_is_refused" {
  command = plan

  variables {
    invoke_trusted_principals = ["arn:aws:iam::123456789012:role/drydock-provisioner"]
  }

  expect_failures = [var.invoke_trusted_principals]
}

run "one_bad_principal_among_good_ones_is_refused" {
  command = plan

  variables {
    invoke_trusted_principals = [
      "arn:aws:iam::111122223333:role/drydock-provisioner",
      "arn:aws:iam::123456789012:role/drydock-provisioner",
    ]
  }

  expect_failures = [var.invoke_trusted_principals]
}

run "a_short_literal_prefix_before_a_wildcard_is_refused" {
  command = plan

  variables {
    invoke_trusted_principals = ["arn:aws:iam::111122223333:role/abcdefg*"]
  }

  expect_failures = [var.invoke_trusted_principals]
}

run "a_single_letter_prefix_is_refused" {
  command = plan

  variables {
    invoke_trusted_principals = ["arn:aws:iam::111122223333:role/a*"]
  }

  expect_failures = [var.invoke_trusted_principals]
}

run "a_hyphen_prefix_is_refused" {
  command = plan

  variables {
    invoke_trusted_principals = ["arn:aws:iam::111122223333:role/-*"]
  }

  expect_failures = [var.invoke_trusted_principals]
}

run "a_single_character_wildcard_after_one_letter_is_refused" {
  command = plan

  variables {
    invoke_trusted_principals = ["arn:aws:iam::111122223333:role/a?*"]
  }

  expect_failures = [var.invoke_trusted_principals]
}

run "a_wildcard_in_the_path_is_refused" {
  command = plan

  variables {
    invoke_trusted_principals = ["arn:aws:iam::111122223333:role/pa*th/drydock-provisioner"]
  }

  expect_failures = [var.invoke_trusted_principals]
}

run "eight_literal_characters_then_a_wildcard_are_accepted" {
  command = plan

  variables {
    invoke_trusted_principals = ["arn:aws:iam::111122223333:role/abcdefgh*"]
  }

  assert {
    condition     = length(jsondecode(aws_iam_role.invoke.assume_role_policy).Statement[0].Condition.ArnLike["aws:PrincipalArn"]) == 1
    error_message = "a literal prefix of eight characters is enough"
  }
}

run "a_short_exact_role_name_is_accepted" {
  command = plan

  variables {
    invoke_trusted_principals = ["arn:aws:iam::111122223333:role/admin"]
  }

  assert {
    condition     = jsondecode(aws_iam_role.invoke.assume_role_policy).Statement[0].Condition.ArnLike["aws:PrincipalArn"][0] == "arn:aws:iam::111122223333:role/admin"
    error_message = "a role without a wildcard may have a short name"
  }
}
