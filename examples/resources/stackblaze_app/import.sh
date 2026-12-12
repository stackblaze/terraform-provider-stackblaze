# An app as project/environment/name. spec_json is filled from the live app.
# Add-on blocks are not imported: declare them and the next apply uses the
# existing add-ons as they are (their credential attributes stay empty,
# since Terraform did not create them).
terraform import stackblaze_app.web shop/production/web
