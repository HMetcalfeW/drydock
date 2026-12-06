# Input rules that no other file covers. Each run keeps the other inputs consistent with the
# account it sets, so only the rule under test can fail.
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

run "a_short_account_id_is_refused" {
  command = plan

  variables {
    aws_account_id            = "1111222233"
    inference_profile_arns    = []
    invoke_trusted_principals = ["arn:aws:iam::1111222233:role/drydock-provisioner"]
  }

  expect_failures = [var.aws_account_id]
}

run "a_long_account_id_is_refused" {
  command = plan

  variables {
    aws_account_id            = "1111222233334"
    inference_profile_arns    = []
    invoke_trusted_principals = ["arn:aws:iam::1111222233334:role/drydock-provisioner"]
  }

  expect_failures = [var.aws_account_id]
}

run "an_account_id_with_a_letter_is_refused" {
  command = plan

  variables {
    aws_account_id            = "11112222333a"
    inference_profile_arns    = []
    invoke_trusted_principals = ["arn:aws:iam::11112222333a:role/drydock-provisioner"]
  }

  expect_failures = [var.aws_account_id]
}

run "an_uppercase_region_is_refused" {
  command = plan

  variables {
    region = "US-EAST-1"
  }

  expect_failures = [var.region]
}

run "a_region_with_an_underscore_is_refused" {
  command = plan

  variables {
    region = "us_east_1"
  }

  expect_failures = [var.region]
}

run "the_example_inputs_plan" {
  command = plan

  assert {
    condition     = output.budget_name == "drydock-bedrock"
    error_message = "the example inputs plan and name the budget"
  }
}
