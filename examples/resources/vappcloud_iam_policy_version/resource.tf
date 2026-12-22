resource "vappcloud_iam_policy_version" "candidate" {
  policy_id      = vappcloud_iam_policy.readonly_vmm.id
  set_as_default = false

  statement {
    actions   = ["vmm:GetVm", "vmm:ListVms", "vmm:ListSessions"]
    resources = ["*"]

    condition {
      operator = "StringEquals"
      key      = "vapp:accountId"
      values   = ["7"]
    }
  }
}
