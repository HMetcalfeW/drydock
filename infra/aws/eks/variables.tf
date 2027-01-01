variable "aws_account_id" {
  description = "The 12-digit account the module is applied to; the provider refuses any other, and every ARN of the account is composed from it."
  type        = string

  validation {
    condition     = can(regex("^[0-9]{12}$", var.aws_account_id))
    error_message = "aws_account_id must be exactly 12 digits."
  }
}

variable "region" {
  description = "The AWS Region of the cluster."
  type        = string

  validation {
    condition     = can(regex("^[a-z]{2}(-[a-z]+)+-[0-9]$", var.region))
    error_message = "region must be a Region name: words joined by hyphens, then a hyphen and a digit."
  }
}

variable "cluster_name" {
  description = "The cluster's name. Every named resource carries it, so that two clusters and everything else in the account stay apart. Not drydock or drydock-*: its roles would be named drydock-*, which the Bedrock module's provisioner policy (docs/aws-bootstrap.md) covers."
  type        = string
  default     = "eks-drydock"

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{2,24}$", var.cluster_name))
    error_message = "cluster_name must be 3 to 25 lower-case letters, digits and hyphens, starting with a letter."
  }

  validation {
    condition     = var.cluster_name != "drydock" && !startswith(var.cluster_name, "drydock-")
    error_message = "cluster_name must not be drydock or start with drydock-: its roles would be named drydock-*, which the Bedrock provisioner policy covers (docs/aws-bootstrap.md)."
  }
}

variable "kubernetes_version" {
  description = "The Kubernetes minor version of the control plane and the nodes. The default follows KUBERNETES_VERSION in install/versions.env (make lint checks it)."
  type        = string
  default     = "1.37"

  validation {
    condition     = can(regex("^1\\.[0-9]{2}$", var.kubernetes_version))
    error_message = "kubernetes_version must be a minor version, like 1.37."
  }

  # Substrate's pods take their certificates from PodCertificateRequest and ClusterTrustBundle, which
  # Kubernetes turned on by default in 1.37. EKS has no setting for feature gates.
  validation {
    condition     = try(tonumber(split(".", var.kubernetes_version)[1]) >= 37, false)
    error_message = "kubernetes_version must be 1.37 or newer: Agent Substrate does not start on an older cluster."
  }
}

variable "availability_zones" {
  description = "Two zones of the region. The first holds the public subnet and the NAT gateway."
  type        = list(string)

  validation {
    condition     = length(var.availability_zones) == 2 && length(distinct(var.availability_zones)) == 2
    error_message = "availability_zones must be two different zones."
  }

  validation {
    condition     = alltrue([for z in var.availability_zones : startswith(z, var.region) && can(regex("^[a-z]$", trimprefix(z, var.region)))])
    error_message = "each of availability_zones must be a zone of region: the region followed by one letter."
  }
}

variable "vpc_cidr" {
  description = "The IPv4 range of the VPC, a /16."
  type        = string
  default     = "10.64.0.0/16"

  validation {
    # cidrnetmask refuses IPv6, and cidrsubnet with no new bits returns the range without its host bits.
    condition     = can(cidrnetmask(var.vpc_cidr)) && endswith(var.vpc_cidr, "/16") && try(cidrsubnet(var.vpc_cidr, 0, 0) == var.vpc_cidr, false)
    error_message = "vpc_cidr must be an IPv4 /16 written as its network address."
  }
}

variable "api_allowed_cidrs" {
  description = "The IPv4 ranges that may reach the public API endpoint: 1 to 5, each a /24 or narrower."
  type        = list(string)

  validation {
    condition     = length(var.api_allowed_cidrs) >= 1 && length(var.api_allowed_cidrs) <= 5
    error_message = "api_allowed_cidrs must hold 1 to 5 ranges."
  }

  validation {
    condition     = alltrue([for c in var.api_allowed_cidrs : can(cidrnetmask(c))])
    error_message = "each of api_allowed_cidrs must be an IPv4 CIDR: an address, a slash and a prefix length."
  }

  validation {
    condition     = !contains(var.api_allowed_cidrs, "0.0.0.0/0")
    error_message = "api_allowed_cidrs never holds 0.0.0.0/0, which is every address."
  }

  # Fixed, not a value: a wider range is a network of strangers, not an operator's address.
  validation {
    condition     = alltrue([for c in var.api_allowed_cidrs : try(tonumber(split("/", c)[1]) >= 24, false)])
    error_message = "no prefix in api_allowed_cidrs may be shorter than /24."
  }
}

variable "log_retention_days" {
  description = "Days CloudWatch keeps the control plane's logs."
  type        = number
  default     = 7

  validation {
    condition     = contains([1, 3, 5, 7, 14, 30], var.log_retention_days)
    error_message = "log_retention_days must be one of 1, 3, 5, 7, 14 or 30."
  }
}

variable "cluster_log_types" {
  description = "The control plane logs to send to CloudWatch."
  type        = list(string)
  default     = ["audit", "authenticator"]

  validation {
    condition     = alltrue([for t in var.cluster_log_types : contains(["api", "audit", "authenticator", "controllerManager", "scheduler"], t)])
    error_message = "cluster_log_types may hold only api, audit, authenticator, controllerManager and scheduler."
  }
}

variable "boundary_policy_name" {
  description = "The permissions boundary of every role the module creates: an IAM policy of the account, made by hand before the first apply."
  type        = string
  default     = "DrydockEksBoundary"

  validation {
    condition     = can(regex("^[A-Za-z0-9+=,.@_-]{1,128}$", var.boundary_policy_name))
    error_message = "boundary_policy_name must be an IAM policy name, with no path."
  }
}

variable "system_instance_type" {
  description = "The instance type of the node that runs the cluster's services. The node image is arm64."
  type        = string
  default     = "m8g.large"

  validation {
    condition     = can(regex("^[a-z0-9]+\\.[a-z0-9]+$", var.system_instance_type))
    error_message = "system_instance_type must be an instance type, like m8g.large."
  }
}

variable "worker_instance_type" {
  description = "The instance type of the node that runs sandboxes. The node image is arm64."
  type        = string
  default     = "m8g.large"

  validation {
    condition     = can(regex("^[a-z0-9]+\\.[a-z0-9]+$", var.worker_instance_type))
    error_message = "worker_instance_type must be an instance type, like m8g.large."
  }
}

variable "worker_nodes" {
  description = "The number of nodes that run sandboxes: 0 while the cluster is idle, else 1."
  type        = number
  default     = 1

  validation {
    condition     = contains([0, 1], var.worker_nodes)
    error_message = "worker_nodes must be 0 or 1."
  }
}

variable "node_disk_gib" {
  description = "The size of each node's root volume, in GiB."
  type        = number
  default     = 50

  validation {
    condition     = var.node_disk_gib >= 20 && var.node_disk_gib <= 200 && var.node_disk_gib == floor(var.node_disk_gib)
    error_message = "node_disk_gib must be a whole number from 20 to 200."
  }
}

variable "operator_trusted_principals" {
  description = "Role ARNs or role ARN patterns in this account that may assume the operator role, matched against aws:PrincipalArn. A wildcard may appear only in the role name, after at least 8 literal characters."
  type        = list(string)

  validation {
    condition     = length(var.operator_trusted_principals) > 0
    error_message = "operator_trusted_principals needs at least one role ARN."
  }

  # Path segments are literal. The name is either literal, or has 8 or more literal characters before
  # the first wildcard, so a pattern like role/a* (every role starting with a) is refused.
  validation {
    condition = alltrue([
      for arn in var.operator_trusted_principals :
      can(regex(format("^arn:aws:iam::%s:role/([A-Za-z0-9+=,.@_-]+/)*([A-Za-z0-9+=,.@_-]+|[A-Za-z0-9+=,.@_-]{8,}[A-Za-z0-9+=,.@_*?-]*)$", var.aws_account_id), arn))
    ])
    error_message = "Every operator_trusted_principals entry must be a role ARN in aws_account_id, never a user, with no wildcard in the path and at least 8 literal characters of the role name before any wildcard."
  }
}

variable "caller_trusted_principals" {
  description = "Role ARNs or role ARN patterns in this account that may assume the caller role, matched against aws:PrincipalArn. A wildcard may appear only in the role name, after at least 8 literal characters."
  type        = list(string)

  validation {
    condition     = length(var.caller_trusted_principals) > 0
    error_message = "caller_trusted_principals needs at least one role ARN."
  }

  # The rule of operator_trusted_principals.
  validation {
    condition = alltrue([
      for arn in var.caller_trusted_principals :
      can(regex(format("^arn:aws:iam::%s:role/([A-Za-z0-9+=,.@_-]+/)*([A-Za-z0-9+=,.@_-]+|[A-Za-z0-9+=,.@_-]{8,}[A-Za-z0-9+=,.@_*?-]*)$", var.aws_account_id), arn))
    ])
    error_message = "Every caller_trusted_principals entry must be a role ARN in aws_account_id, never a user, with no wildcard in the path and at least 8 literal characters of the role name before any wildcard."
  }
}

variable "operator_aws_profile" {
  description = "The AWS CLI profile the operator signs in with; it goes into the trust output."
  type        = string
  default     = "drydock"

  validation {
    condition     = can(regex("^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$", var.operator_aws_profile))
    error_message = "operator_aws_profile must be 1 to 64 letters, digits, dots, hyphens and underscores, not starting with a dot or a hyphen."
  }
}

variable "caller_aws_profile" {
  description = "The AWS CLI profile a caller signs in with; it goes into the caller_trust output."
  type        = string
  default     = "drydock"

  validation {
    condition     = can(regex("^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$", var.caller_aws_profile))
    error_message = "caller_aws_profile must be 1 to 64 letters, digits, dots, hyphens and underscores, not starting with a dot or a hyphen."
  }
}
