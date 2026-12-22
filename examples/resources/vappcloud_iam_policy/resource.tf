resource "vappcloud_iam_policy" "readonly_vmm" {
  name        = "readonly-vmm"
  description = "Allow operators to inspect VMM state"

  statement {
    actions   = ["vmm:GetVm", "vmm:ListVms"]
    resources = ["*"]
  }

  # Explicit denies override every allow.
  statement {
    effect    = "Deny"
    actions   = ["vmm:DeleteVm"]
    resources = ["*"]
  }
}
