resource "superset_dataset_import" "example" {
  source_dir      = "${path.module}/dashboards/my_dashboard"
  force_overwrite = true

  database_secrets = {
    "db-uuid" = var.db_password
  }

  database_overrides = {
    "db-uuid" = jsonencode({
      sqlalchemy_uri = "postgresql://user:pass@host:5432/mydb"
    })
  }

  # Superset user IDs to add to the owners of every imported dataset.
  # Include the user the provider logs in as: Superset adds it on every import.
  owners = [superset_user.analyst.id, var.provider_user_id]

  # Exclude files from hashing to avoid spurious diffs
  skip_files = [".*terragrunt.*", "\\.terraform\\.lock\\.hcl"]
}
