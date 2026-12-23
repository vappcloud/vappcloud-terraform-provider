resource "vappcloud_iam_policy" "readonly_vmm" {
  account_id  = "acc_example"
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
