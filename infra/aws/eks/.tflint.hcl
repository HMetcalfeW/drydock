plugin "terraform" {
  enabled = true
  preset  = "recommended"
}

# The ruleset is the single binary .bin/tflint-ruleset-aws, found through TFLINT_PLUGIN_DIR, as for the
# Bedrock module, so `tflint --init` and its separate download are not used.
plugin "aws" {
  enabled = true
}

rule "aws_resource_missing_tags" {
  enabled = true
  tags    = ["drydock:cluster"]
}
