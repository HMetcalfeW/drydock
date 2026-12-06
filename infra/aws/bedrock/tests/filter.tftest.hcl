# The budget's two filter modes (A7).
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

run "service_filter_while_the_tag_key_is_unset" {
  command = plan

  assert {
    condition     = aws_budgets_budget.bedrock.filter_expression[0].dimensions[0].key == "SERVICE"
    error_message = "a SERVICE dimension filter"
  }

  assert {
    condition     = toset(aws_budgets_budget.bedrock.filter_expression[0].dimensions[0].values) == toset(var.budget_services) && contains(var.budget_services, "Amazon Bedrock")
    error_message = "the filter carries the services from the tfvars, which include Amazon Bedrock"
  }

  assert {
    condition     = length(aws_budgets_budget.bedrock.filter_expression[0].tags) == 0
    error_message = "no tag filter"
  }

  assert {
    condition     = length(aws_ce_cost_allocation_tag.drydock) == 0
    error_message = "no cost allocation tag is activated"
  }
}

run "given_service_names_are_used" {
  command = plan

  variables {
    budget_services = ["Amazon Bedrock", "Example Marketplace Service"]
  }

  assert {
    condition     = toset(aws_budgets_budget.bedrock.filter_expression[0].dimensions[0].values) == toset(var.budget_services)
    error_message = "the filter carries exactly the given services"
  }
}

run "tag_filter_when_the_tag_key_is_set" {
  command = plan

  variables {
    cost_tag_key = "drydock"
  }

  assert {
    condition     = aws_budgets_budget.bedrock.filter_expression[0].tags[0].key == "drydock"
    error_message = "the tag filter is on the given key"
  }

  assert {
    condition     = toset(aws_budgets_budget.bedrock.filter_expression[0].tags[0].values) == toset(["true"])
    error_message = "with the value true"
  }

  assert {
    condition     = length(aws_budgets_budget.bedrock.filter_expression[0].dimensions) == 0
    error_message = "no service filter alongside it"
  }

  assert {
    condition     = length(aws_ce_cost_allocation_tag.drydock) == 1
    error_message = "one cost allocation tag"
  }

  assert {
    condition     = aws_ce_cost_allocation_tag.drydock[0].tag_key == "drydock" && aws_ce_cost_allocation_tag.drydock[0].status == "Active"
    error_message = "the given key, Active"
  }
}

run "no_service_name_is_refused" {
  command = plan

  variables {
    budget_services = []
  }

  expect_failures = [var.budget_services]
}

run "an_empty_tag_key_is_refused" {
  command = plan

  variables {
    cost_tag_key = ""
  }

  expect_failures = [var.cost_tag_key]
}

run "the_prefixed_tag_key_is_accepted" {
  command = plan

  variables {
    cost_tag_key = join("/", ["iamPrincipal", "drydock"])
  }

  assert {
    condition     = aws_budgets_budget.bedrock.filter_expression[0].tags[0].key == join("/", ["iamPrincipal", "drydock"])
    error_message = "the iamPrincipal/ form of the role's tag key is accepted"
  }
}

run "a_tag_key_the_role_does_not_carry_is_refused" {
  command = plan

  variables {
    cost_tag_key = join("-", ["other", "tag"])
  }

  expect_failures = [var.cost_tag_key]
}

run "an_empty_service_name_is_refused" {
  command = plan

  variables {
    budget_services = ["Amazon Bedrock", " "]
  }

  expect_failures = [var.budget_services]
}
