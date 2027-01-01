# The input rules. Each run takes eks.tfvars.example (-var-file) and changes one input, so that only the
# rule under test can fail.
mock_provider "aws" {
  # The mock invents computed values, and the provider validates ARNs, so give the ARN a valid shape.
  mock_resource "aws_iam_role" {
    defaults = {
      arn = "arn:aws:iam::111122223333:role/mock"
    }
  }
}

run "the_example_inputs_plan" {
  command = plan
}

# --- api_allowed_cidrs ---------------------------------------------------------------------------

run "five_ranges_down_to_a_24_are_accepted" {
  command = plan

  variables {
    api_allowed_cidrs = ["203.0.113.1/32", "203.0.113.2/31", "203.0.113.4/30", "203.0.113.8/29", "203.0.113.0/24"]
  }
}

run "every_address_is_refused" {
  command = plan

  variables {
    api_allowed_cidrs = ["0.0.0.0/0"]
  }

  expect_failures = [var.api_allowed_cidrs]
}

run "every_address_beside_a_narrow_range_is_refused" {
  command = plan

  variables {
    api_allowed_cidrs = ["203.0.113.7/32", "0.0.0.0/0"]
  }

  expect_failures = [var.api_allowed_cidrs]
}

run "a_23_is_refused" {
  command = plan

  variables {
    api_allowed_cidrs = ["203.0.113.7/23"]
  }

  expect_failures = [var.api_allowed_cidrs]
}

run "an_empty_list_is_refused" {
  command = plan

  variables {
    api_allowed_cidrs = []
  }

  expect_failures = [var.api_allowed_cidrs]
}

run "six_ranges_are_refused" {
  command = plan

  variables {
    api_allowed_cidrs = ["203.0.113.1/32", "203.0.113.2/32", "203.0.113.3/32", "203.0.113.4/32", "203.0.113.5/32", "203.0.113.6/32"]
  }

  expect_failures = [var.api_allowed_cidrs]
}

run "an_address_with_no_prefix_is_refused" {
  command = plan

  variables {
    api_allowed_cidrs = ["203.0.113.7"]
  }

  expect_failures = [var.api_allowed_cidrs]
}

run "an_ipv6_range_is_refused" {
  command = plan

  variables {
    api_allowed_cidrs = ["2001:db8::/32"]
  }

  expect_failures = [var.api_allowed_cidrs]
}

# --- availability_zones --------------------------------------------------------------------------

run "three_zones_are_refused" {
  command = plan

  variables {
    availability_zones = ["us-east-1a", "us-east-1b", "us-east-1c"]
  }

  expect_failures = [var.availability_zones]
}

run "one_zone_is_refused" {
  command = plan

  variables {
    availability_zones = ["us-east-1a"]
  }

  expect_failures = [var.availability_zones]
}

run "one_zone_twice_is_refused" {
  command = plan

  variables {
    availability_zones = ["us-east-1a", "us-east-1a"]
  }

  expect_failures = [var.availability_zones]
}

run "a_zone_of_another_region_is_refused" {
  command = plan

  variables {
    availability_zones = ["us-east-1a", "xx-test-1b"]
  }

  expect_failures = [var.availability_zones]
}

run "the_region_is_not_a_zone" {
  command = plan

  variables {
    availability_zones = ["us-east-1a", "us-east-1"]
  }

  expect_failures = [var.availability_zones]
}

# --- account, region, names ----------------------------------------------------------------------

run "a_short_account_id_is_refused" {
  command = plan

  variables {
    aws_account_id = "1111222233"
  }

  expect_failures = [var.aws_account_id]
}

run "an_account_id_with_a_letter_is_refused" {
  command = plan

  variables {
    aws_account_id = "11112222333a"
  }

  expect_failures = [var.aws_account_id]
}

# The zones follow the bad region, so that only the region's rule fails.
run "a_region_with_no_number_is_refused" {
  command = plan

  variables {
    region             = "us-east"
    availability_zones = ["us-easta", "us-eastb"]
  }

  expect_failures = [var.region]
}

run "an_uppercase_region_is_refused" {
  command = plan

  variables {
    region             = "US-EAST-1"
    availability_zones = ["US-EAST-1a", "US-EAST-1b"]
  }

  expect_failures = [var.region]
}

run "a_three_letter_cluster_name_is_accepted" {
  command = plan

  variables {
    cluster_name = "abc"
  }
}

run "a_25_letter_cluster_name_is_accepted" {
  command = plan

  variables {
    cluster_name = "abcdefghijklmnopqrstuvwxy"
  }
}

run "a_two_letter_cluster_name_is_refused" {
  command = plan

  variables {
    cluster_name = "ab"
  }

  expect_failures = [var.cluster_name]
}

run "a_26_letter_cluster_name_is_refused" {
  command = plan

  variables {
    cluster_name = "abcdefghijklmnopqrstuvwxyz"
  }

  expect_failures = [var.cluster_name]
}

run "a_cluster_name_that_starts_with_a_digit_is_refused" {
  command = plan

  variables {
    cluster_name = "1drydock"
  }

  expect_failures = [var.cluster_name]
}

run "a_cluster_name_with_an_underscore_is_refused" {
  command = plan

  variables {
    cluster_name = "drydock_eks"
  }

  expect_failures = [var.cluster_name]
}

run "an_uppercase_cluster_name_is_refused" {
  command = plan

  variables {
    cluster_name = "Drydock"
  }

  expect_failures = [var.cluster_name]
}

run "a_cluster_named_drydock_is_refused" {
  command = plan

  variables {
    cluster_name = "drydock"
  }

  expect_failures = [var.cluster_name]
}

run "a_cluster_name_that_starts_with_drydock_and_a_hyphen_is_refused" {
  command = plan

  variables {
    cluster_name = "drydock-eks"
  }

  expect_failures = [var.cluster_name]
}

run "a_cluster_named_drydocks_is_accepted" {
  command = plan

  variables {
    cluster_name = "drydocks"
  }
}

# --- versions, network, logs, boundary -----------------------------------------------------------

run "a_patch_version_is_refused" {
  command = plan

  variables {
    kubernetes_version = "1.37.0"
  }

  expect_failures = [var.kubernetes_version]
}

run "a_one_digit_minor_is_refused" {
  command = plan

  variables {
    kubernetes_version = "1.9"
  }

  expect_failures = [var.kubernetes_version]
}

run "a_version_without_pod_certificates_is_refused" {
  command = plan

  variables {
    kubernetes_version = "1.36"
  }

  expect_failures = [var.kubernetes_version]
}

run "a_vpc_range_that_is_not_a_16_is_refused" {
  command = plan

  variables {
    vpc_cidr = "10.64.0.0/20"
  }

  expect_failures = [var.vpc_cidr]
}

run "a_vpc_range_with_host_bits_is_refused" {
  command = plan

  variables {
    vpc_cidr = "10.64.1.0/16"
  }

  expect_failures = [var.vpc_cidr]
}

run "a_vpc_range_with_no_prefix_is_refused" {
  command = plan

  variables {
    vpc_cidr = "10.64.0.0"
  }

  expect_failures = [var.vpc_cidr]
}

run "logs_kept_for_ever_are_refused" {
  command = plan

  variables {
    log_retention_days = 0
  }

  expect_failures = [var.log_retention_days]
}

run "a_retention_that_is_not_listed_is_refused" {
  command = plan

  variables {
    log_retention_days = 2
  }

  expect_failures = [var.log_retention_days]
}

run "an_unknown_log_type_is_refused" {
  command = plan

  variables {
    cluster_log_types = ["audit", "all"]
  }

  expect_failures = [var.cluster_log_types]
}

run "an_empty_boundary_name_is_refused" {
  command = plan

  variables {
    boundary_policy_name = ""
  }

  expect_failures = [var.boundary_policy_name]
}

run "a_boundary_with_a_path_is_refused" {
  command = plan

  variables {
    boundary_policy_name = "path/DrydockEksBoundary"
  }

  expect_failures = [var.boundary_policy_name]
}
