# Everything here is named drydock-* and tagged drydock=true (docs/plans/bedrock.md, section 14).
# Documents are built with jsonencode and ARNs are composed from the account and the fixed names,
# so every property is known at plan time and can be asserted offline by tests/*.tftest.hcl.

locals {
  tags = { drydock = "true" }

  invoke_role_name        = "drydock-bedrock-invoke"
  invoke_policy_name      = "drydock-bedrock-invoke"
  stop_policy_name        = "drydock-bedrock-stop"
  budget_action_role_name = "drydock-budget-action"
  budget_action_policy    = "drydock-budget-action"
  budget_name             = "drydock-bedrock"
  boundary_name           = "DrydockBoundary"

  iam_arn             = "arn:aws:iam::${var.aws_account_id}"
  invoke_role_arn     = "${local.iam_arn}:role/${local.invoke_role_name}"
  budget_action_arn   = "${local.iam_arn}:role/${local.budget_action_role_name}"
  stop_policy_arn     = "${local.iam_arn}:policy/${local.stop_policy_name}"
  boundary_policy_arn = "${local.iam_arn}:policy/${local.boundary_name}"
  budget_arn          = "arn:aws:budgets::${var.aws_account_id}:budget/${local.budget_name}"
  # Budgets may present the budget's ARN or an action ARN (budget/<name>/action/<id>) as the source,
  # so the trust matches the name as a prefix.
  budget_source_arns = "${local.budget_arn}*"
  invoke_actions     = ["bedrock:InvokeModel", "bedrock:InvokeModelWithResponseStream"]
  through_profiles   = length(var.inference_profile_arns) > 0
  tag_filter         = var.cost_tag_key != null
  budget_notifications = [
    { threshold = 50, type = "ACTUAL" },
    { threshold = 80, type = "ACTUAL" },
    { threshold = 100, type = "ACTUAL" },
    { threshold = 100, type = "FORECASTED" },
  ]

  # With profiles: the profiles may be called, and the models only through those profiles (F11, D6).
  invoke_statements = concat(
    local.through_profiles ? [{
      Sid      = "InvokeThroughTheProfiles"
      Effect   = "Allow"
      Action   = local.invoke_actions
      Resource = var.inference_profile_arns
    }] : [],
    [merge({
      Sid      = "InvokeTheNamedModels"
      Effect   = "Allow"
      Action   = local.invoke_actions
      Resource = var.model_arns
      }, local.through_profiles ? {
      Condition = { StringLike = { "bedrock:InferenceProfileArn" = var.inference_profile_arns } }
    } : {})],
  )
}

# --- the invoke role -----------------------------------------------------------------------------

resource "aws_iam_policy" "invoke" {
  name = local.invoke_policy_name
  policy = jsonencode({
    Version   = "2012-10-17"
    Statement = local.invoke_statements
  })
  tags = local.tags
}

# The stop is a Deny that nothing in this module attaches: the budget action does, outside this
# state, so an apply never detaches it (A8).
resource "aws_iam_policy" "stop" {
  name = local.stop_policy_name
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid      = "StopBedrockInvocation"
      Effect   = "Deny"
      Action   = "bedrock:InvokeModel*"
      Resource = "*"
    }]
  })
  tags = local.tags
}

resource "aws_iam_role" "invoke" {
  name                 = local.invoke_role_name
  max_session_duration = 3600
  permissions_boundary = local.boundary_policy_arn
  # A destroy detaches the stop policy the budget action attached, then deletes the role.
  force_detach_policies = true
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "AssumeFromTheNamedPrincipals"
      Effect    = "Allow"
      Principal = { AWS = "${local.iam_arn}:root" }
      Action    = "sts:AssumeRole"
      Condition = { ArnLike = { "aws:PrincipalArn" = var.invoke_trusted_principals } }
    }]
  })
  tags = local.tags

  depends_on = [aws_iam_policy.stop]
}

resource "aws_iam_role_policy_attachment" "invoke" {
  role       = aws_iam_role.invoke.name
  policy_arn = aws_iam_policy.invoke.arn
}

# --- the budget action's role --------------------------------------------------------------------

resource "aws_iam_role" "budget_action" {
  name                 = local.budget_action_role_name
  permissions_boundary = local.boundary_policy_arn
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "AssumeByBudgetsOnly"
      Effect    = "Allow"
      Principal = { Service = "budgets.amazonaws.com" }
      Action    = "sts:AssumeRole"
      Condition = {
        StringEquals = { "aws:SourceAccount" = var.aws_account_id }
        ArnLike      = { "aws:SourceArn" = local.budget_source_arns }
      }
    }]
  })
  tags = local.tags
}

resource "aws_iam_policy" "budget_action" {
  name = local.budget_action_policy
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "AttachAndDetachTheStopPolicyOnTheInvokeRole"
      Effect    = "Allow"
      Action    = ["iam:AttachRolePolicy", "iam:DetachRolePolicy"]
      Resource  = local.invoke_role_arn
      Condition = { ArnEquals = { "iam:PolicyARN" = local.stop_policy_arn } }
    }]
  })
  tags = local.tags
}

resource "aws_iam_role_policy_attachment" "budget_action" {
  role       = aws_iam_role.budget_action.name
  policy_arn = aws_iam_policy.budget_action.arn
}

# --- the budget and its stop ---------------------------------------------------------------------

resource "aws_ce_cost_allocation_tag" "drydock" {
  count = local.tag_filter ? 1 : 0

  tag_key = var.cost_tag_key
  status  = "Active"
}

resource "aws_budgets_budget" "bedrock" {
  name        = local.budget_name
  budget_type = "COST"
  time_unit   = "MONTHLY"
  # One decimal, always: AWS reports amounts as 25.0, and the variable allows at most one decimal.
  limit_amount = format("%.1f", var.monthly_cap_usd)
  limit_unit   = "USD"
  tags         = local.tags
  # The provider requires metrics whenever filter_expression is used.
  metrics = ["UnblendedCost"]

  filter_expression {
    dynamic "dimensions" {
      for_each = local.tag_filter ? [] : [1]
      content {
        key           = "SERVICE"
        values        = var.budget_services
        match_options = ["EQUALS"]
      }
    }
    dynamic "tags" {
      for_each = local.tag_filter ? [1] : []
      content {
        key           = var.cost_tag_key
        values        = ["true"]
        match_options = ["EQUALS"]
      }
    }
  }

  dynamic "notification" {
    for_each = local.budget_notifications
    content {
      comparison_operator        = "GREATER_THAN"
      threshold                  = notification.value.threshold
      threshold_type             = "PERCENTAGE"
      notification_type          = notification.value.type
      subscriber_email_addresses = [var.budget_email]
    }
  }

  depends_on = [aws_ce_cost_allocation_tag.drydock]
}

resource "aws_budgets_budget_action" "stop" {
  budget_name        = aws_budgets_budget.bedrock.name
  action_type        = "APPLY_IAM_POLICY"
  approval_model     = "AUTOMATIC"
  notification_type  = "ACTUAL"
  execution_role_arn = local.budget_action_arn
  tags               = local.tags

  action_threshold {
    action_threshold_type  = "PERCENTAGE"
    action_threshold_value = 100
  }

  definition {
    iam_action_definition {
      policy_arn = local.stop_policy_arn
      roles      = [local.invoke_role_name]
    }
  }

  subscriber {
    subscription_type = "EMAIL"
    address           = var.budget_email
  }

  # The composed ARNs carry no dependency, so name the real ones.
  depends_on = [
    aws_iam_policy.stop,
    aws_iam_role.invoke,
    aws_iam_role.budget_action,
    aws_iam_role_policy_attachment.budget_action,
  ]
}
