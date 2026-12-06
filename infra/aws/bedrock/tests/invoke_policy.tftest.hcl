# The invoke policy (D6). Inputs come from aws.tfvars.example (hack/aws.sh test passes it with
# -var-file); each run overrides only what it tests.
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

run "one_statement_without_profiles" {
  command = plan

  variables {
    inference_profile_arns = []
  }

  assert {
    condition     = length(jsondecode(aws_iam_policy.invoke.policy).Statement) == 1
    error_message = "with no inference profile the policy has one statement"
  }

  assert {
    condition     = toset(jsondecode(aws_iam_policy.invoke.policy).Statement[0].Resource) == toset(var.model_arns)
    error_message = "the resources are exactly the given model ARNs"
  }

  assert {
    condition = toset(jsondecode(aws_iam_policy.invoke.policy).Statement[0].Action) == toset([
      "bedrock:InvokeModel",
      "bedrock:InvokeModelWithResponseStream",
    ])
    error_message = "the actions are exactly InvokeModel and InvokeModelWithResponseStream"
  }

  assert {
    condition     = jsondecode(aws_iam_policy.invoke.policy).Statement[0].Effect == "Allow" && !contains(keys(jsondecode(aws_iam_policy.invoke.policy).Statement[0]), "Condition")
    error_message = "an Allow without a condition when no profile is given"
  }

  assert {
    condition     = aws_iam_policy.invoke.name == "drydock-bedrock-invoke" && aws_iam_policy.invoke.tags.drydock == "true"
    error_message = "the policy is named drydock-bedrock-invoke and tagged"
  }
}

run "several_models_are_all_named" {
  command = plan

  variables {
    inference_profile_arns = []
    model_arns = [
      "arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-example-haiku-v1:0",
      "arn:aws:bedrock:us-east-2::foundation-model/anthropic.claude-example-haiku-v1:0",
    ]
  }

  assert {
    condition     = toset(jsondecode(aws_iam_policy.invoke.policy).Statement[0].Resource) == toset(var.model_arns)
    error_message = "one resource per given model ARN, nothing added"
  }
}

run "profiles_add_a_statement_and_the_condition" {
  command = plan

  assert {
    condition     = length(jsondecode(aws_iam_policy.invoke.policy).Statement) == 2
    error_message = "a profile statement and a model statement"
  }

  assert {
    condition     = toset(jsondecode(aws_iam_policy.invoke.policy).Statement[0].Resource) == toset(var.inference_profile_arns)
    error_message = "the first statement names exactly the profiles"
  }

  assert {
    condition     = toset(jsondecode(aws_iam_policy.invoke.policy).Statement[1].Resource) == toset(var.model_arns)
    error_message = "the second statement names exactly the models"
  }

  assert {
    condition     = toset(jsondecode(aws_iam_policy.invoke.policy).Statement[1].Condition.StringLike["bedrock:InferenceProfileArn"]) == toset(var.inference_profile_arns)
    error_message = "the model statement carries the bedrock:InferenceProfileArn condition"
  }

  assert {
    condition = alltrue([
      for s in jsondecode(aws_iam_policy.invoke.policy).Statement :
      toset(s.Action) == toset(["bedrock:InvokeModel", "bedrock:InvokeModelWithResponseStream"]) && s.Effect == "Allow"
    ])
    error_message = "every statement allows exactly the two invoke actions"
  }
}

run "no_model_is_refused" {
  command = plan

  variables {
    model_arns = []
  }

  expect_failures = [var.model_arns]
}

run "a_wildcard_model_is_refused" {
  command = plan

  variables {
    model_arns = ["arn:aws:bedrock:us-east-1::foundation-model/*"]
  }

  expect_failures = [var.model_arns]
}

run "a_wildcard_inside_a_model_id_is_refused" {
  command = plan

  variables {
    model_arns = ["arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-*"]
  }

  expect_failures = [var.model_arns]
}

run "a_bare_star_is_refused" {
  command = plan

  variables {
    model_arns = ["*"]
  }

  expect_failures = [var.model_arns]
}

run "a_wildcard_next_to_a_good_model_is_refused" {
  command = plan

  variables {
    model_arns = [
      "arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-example-haiku-v1:0",
      "arn:aws:bedrock:*::foundation-model/anthropic.claude-example-haiku-v1:0",
    ]
  }

  expect_failures = [var.model_arns]
}

run "an_inference_profile_is_not_a_model_arn" {
  command = plan

  variables {
    model_arns = ["arn:aws:bedrock:us-east-1:111122223333:inference-profile/us.anthropic.claude-example-haiku-v1:0"]
  }

  expect_failures = [var.model_arns]
}

run "an_arn_of_another_service_is_not_a_model_arn" {
  command = plan

  variables {
    model_arns = ["arn:aws:iam::111122223333:role/drydock-bedrock-invoke"]
  }

  expect_failures = [var.model_arns]
}

run "a_profile_in_another_account_is_refused" {
  command = plan

  variables {
    inference_profile_arns = ["arn:aws:bedrock:us-east-1:123456789012:inference-profile/us.anthropic.claude-example-haiku-v1:0"]
  }

  expect_failures = [var.inference_profile_arns]
}

run "a_wildcard_profile_is_refused" {
  command = plan

  variables {
    inference_profile_arns = ["arn:aws:bedrock:us-east-1:111122223333:inference-profile/*"]
  }

  expect_failures = [var.inference_profile_arns]
}

run "a_foundation_model_is_not_a_profile_arn" {
  command = plan

  variables {
    inference_profile_arns = ["arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-example-haiku-v1:0"]
  }

  expect_failures = [var.inference_profile_arns]
}
