plugin "terraform" {
  enabled = true
  preset  = "recommended"
}

# The ruleset is the single binary .bin/tflint-ruleset-aws, found through TFLINT_PLUGIN_DIR
# (hack/aws.sh lint), so `tflint --init` and its separate download are not used.
plugin "aws" {
  enabled = true
}

rule "aws_resource_missing_tags" {
  enabled = true
  tags    = ["drydock"]
}
