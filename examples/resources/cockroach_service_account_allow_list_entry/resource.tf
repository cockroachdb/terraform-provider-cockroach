resource "cockroach_service_account_allow_list_entry" "ci" {
  service_account_id = cockroach_service_account.ci.id
  name               = "ci-runners"
  cidr_ip            = "192.0.2.0"
  cidr_mask          = 24
}
