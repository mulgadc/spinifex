package migrationv1

// ServicePrincipal is the service that a role used by a migration must trust,
// and the iam:PassedToService value of the PassRole check that passes it.
const ServicePrincipal = "migration.spinifex.com"
