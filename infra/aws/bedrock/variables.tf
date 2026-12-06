variable "aws_account_id" {
  description = "The 12-digit account the module is applied to; the provider refuses any other, and every ARN is composed from it."
  type        = string

  validation {
    condition     = can(regex("^[0-9]{12}$", var.aws_account_id))
    error_message = "aws_account_id must be exactly 12 digits."
  }
}

variable "region" {
  description = "The AWS Region of the provider; IAM and Budgets are global, so it only selects the endpoint."
  type        = string

  validation {
    condition     = can(regex("^[a-z0-9-]+$", var.region))
    error_message = "region must be lower-case letters, digits and hyphens, like a Region name."
  }
}

variable "model_arns" {
  description = "Foundation-model ARNs the invoke role may call, one per Region an inference profile routes to. No wildcard."
  type        = list(string)

  validation {
    condition     = length(var.model_arns) > 0
    error_message = "model_arns needs at least one foundation-model ARN."
  }

  validation {
    condition = alltrue([
      for arn in var.model_arns :
      can(regex("^arn:aws:bedrock:[a-z0-9-]+::foundation-model/[A-Za-z0-9][A-Za-z0-9._:-]*$", arn))
    ])
    error_message = "Every model_arns entry must be a foundation-model ARN (arn:aws:bedrock:<region>::foundation-model/<model-id>) with no wildcard."
  }
}

variable "inference_profile_arns" {
  description = "Inference-profile ARNs in this account the invoke role may call through; empty when the model is called directly. No wildcard."
  type        = list(string)
  default     = []

  validation {
    condition = alltrue([
      for arn in var.inference_profile_arns :
      can(regex(format("^arn:aws:bedrock:[a-z0-9-]+:%s:inference-profile/[A-Za-z0-9][A-Za-z0-9._:-]*$", var.aws_account_id), arn))
    ])
    error_message = "Every inference_profile_arns entry must be an inference-profile ARN in aws_account_id with no wildcard."
  }
}

variable "invoke_trusted_principals" {
  description = "Role ARNs or role ARN patterns in this account that may assume the invoke role, matched against aws:PrincipalArn. A wildcard may appear only in the role name, after at least 8 literal characters."
  type        = list(string)

  validation {
    condition     = length(var.invoke_trusted_principals) > 0
    error_message = "invoke_trusted_principals needs at least one role ARN."
  }

  # Path segments are literal. The name is either literal, or has 8 or more literal characters before
  # the first wildcard, so a pattern like role/a* (every role starting with a) is refused.
  validation {
    condition = alltrue([
      for arn in var.invoke_trusted_principals :
      can(regex(format("^arn:aws:iam::%s:role/([A-Za-z0-9+=,.@_-]+/)*([A-Za-z0-9+=,.@_-]+|[A-Za-z0-9+=,.@_-]{8,}[A-Za-z0-9+=,.@_*?-]*)$", var.aws_account_id), arn))
    ])
    error_message = "Every invoke_trusted_principals entry must be a role ARN in aws_account_id, never a user, with no wildcard in the path and at least 8 literal characters of the role name before any wildcard."
  }
}

variable "budget_email" {
  description = "Address that receives the budget alerts and the budget action's notice."
  type        = string

  validation {
    condition     = can(regex("^[^@[:space:]]+@[^@[:space:]]+$", var.budget_email))
    error_message = "budget_email must be an email address."
  }
}

variable "monthly_cap_usd" {
  description = "The monthly budget in US dollars; at 100 percent actual the budget action attaches the stop policy."
  type        = number
  default     = 25

  validation {
    condition     = var.monthly_cap_usd > 0
    error_message = "monthly_cap_usd must be greater than zero."
  }

  validation {
    condition     = can(regex("^[0-9]+([.][0-9])?$", tostring(var.monthly_cap_usd)))
    error_message = "monthly_cap_usd takes at most one decimal place, so the budget's amount is stable."
  }
}

variable "budget_services" {
  description = "Service names the budget filters on while cost_tag_key is unset. Required, no default: include both Amazon Bedrock and the model's AWS Marketplace edition name, because Claude usage may be billed under either."
  type        = list(string)

  validation {
    condition     = length(var.budget_services) > 0
    error_message = "budget_services needs at least one service name."
  }

  validation {
    condition     = alltrue([for name in var.budget_services : length(trimspace(name)) > 0])
    error_message = "budget_services must not hold an empty name."
  }
}

variable "cost_tag_key" {
  description = "When set, activates this cost allocation tag (an account-wide billing setting) and filters the budget on it with value true; unset keeps the service-name filter. It must be a tag key of the invoke role (drydock), optionally with the iamPrincipal/ prefix the cost reports use."
  type        = string
  default     = null

  # The only tag the invoke role carries is drydock (local.tags in main.tf); a key the role does not
  # carry would filter the budget on nothing.
  validation {
    condition     = var.cost_tag_key == null || can(regex("^(iamPrincipal/)?drydock$", coalesce(var.cost_tag_key, " ")))
    error_message = "cost_tag_key must be unset or the invoke role's tag key, drydock (or iamPrincipal/drydock)."
  }
}
