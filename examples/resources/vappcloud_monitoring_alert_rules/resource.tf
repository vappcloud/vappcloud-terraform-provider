resource "vappcloud_monitoring_alert_rules" "all" {
  account_id = vappcloud_account.example.id

  rules = {
    "High CPU" = {
      metric      = "vapp.container.cpu.utilization"
      class       = "platform"
      aggregation = "avg"
      operator    = ">"
      threshold   = 80
      for_seconds = 300
    }
    "Web restarts" = {
      metric         = "vapp.container.restarts"
      class          = "platform"
      aggregation    = "rate"
      operator       = ">"
      threshold      = 0
      severity       = "critical"
      application_id = vappcloud_application_instance.web.id
    }
  }
}
