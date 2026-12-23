---
page_title: "Application Load Balancing - VAppCloud"
subcategory: "Guides"
description: |-
  Select the immutable Maglev traffic policy for application instances.
---

# Application load balancing

`vappcloud_application_instance.load_balancing_policy` accepts exactly
`round_robin` or `connection_persistence`. The provider defaults the plan to
`round_robin` client-side and always sends that value explicitly during
creation. Changing it requires replacement.

`round_robin` is the product name for Maglev five-tuple flow-hash
distribution, not cyclic request rotation. `connection_persistence` uses
source-IP affinity through the same Maglev table, excluding the client source
port. It is not cookie-based HTTP session persistence.

    resource "vappcloud_application_instance" "web" {
      # ...
      load_balancing_policy = "connection_persistence"
    }

## Replica placement

Applications install onto a node pool (`pool`, or `pool_selector` labels).
The platform chooses the member VMMs and reports them in the computed
`placements` attribute; there is no per-VMM placement input.
`topology_spread` controls how replicas spread across members:

    pool      = vappcloud_node_pool.general.name
    replicas  = 3
    topology_spread = {
      max_skew           = 1
      when_unsatisfiable = "DO_NOT_SCHEDULE" # or SCHEDULE_ANYWAY
    }
