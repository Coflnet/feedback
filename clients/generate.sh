#!/usr/bin/env bash
# Regenerates the Go clients for the Payments, SkyIndexer and BazaarPro-API
# internal services.
#
# Only the operations the legal cancellation worker needs are generated. The
# committed openapi.subset.json files are the inputs; refresh them from a full
# swagger.json of each service by passing the full specs:
#
#   clients/generate.sh [payments-swagger.json] [indexer-swagger.json] [bazaarpro-internal.openapi.yaml]
#
# BazaarPro-API's docs/internal-api.openapi.yaml is hand-written and holds only
# the internal operations Feedback calls, so it is copied as is; review the
# diff of bazaarpro/openapi.subset.yaml when refreshing it.
#
# Producing a full swagger.json (same as each service's .github/workflows/package.yml):
#   dotnet build <Service>.csproj -c Release
#   dotnet tool install --tool-path ./swashbuckle-cli Swashbuckle.AspNetCore.Cli --version <project's Swashbuckle version>
#   ./swashbuckle-cli/swagger tofile --output swagger.json bin/Release/net10.0/<Service>.dll v1
# or download the deployed one from http://<service>/swagger/v1/swagger.json.
# The Payments operations in the committed subset were checked identical between
# the deployed spec and a Release build of origin/main (4c55ef2); the invoices
# operation was added from a Release build of 362f8f8.
set -euo pipefail

# v2.9.0+ needs github.com/oapi-codegen/runtime v1.9+, which requires Go 1.26.
OAPI_CODEGEN_VERSION=v2.8.2
cd "$(dirname "$0")"

# Keep the operation, give it a stable operationId (Swashbuckle emits none),
# keep only the application/json response and only the schema fields used.
subset_payments() {
	jq '{
		openapi, info,
		paths: {
			"/api/Subscription/u/{userId}": {
				get: (.paths["/api/Subscription/u/{userId}"].get
					| .operationId = "GetUserSubscriptions"
					| .responses["200"].content |= {"application/json": .["application/json"]})
			},
			"/api/Subscription/cancel/{subscriptionId}": {
				delete: (.paths["/api/Subscription/cancel/{subscriptionId}"].delete
					| .operationId = "CancelSubscription")
			},
			"/api/Subscription/{subscriptionId}/invoices": {
				get: (.paths["/api/Subscription/{subscriptionId}/invoices"].get
					| .operationId = "GetSubscriptionInvoices"
					| .responses["200"].content |= {"application/json": .["application/json"]})
			}
		},
		components: {schemas: {
			UserSubscription: (.components.schemas.UserSubscription
				| {type, properties: (.properties | with_entries(select(.key | IN(
					"id", "providerSlug", "externalId", "providerPlanId", "status",
					"renewsAt", "endsAt", "canResume", "manageUrl", "product", "checkoutCountry", "checkoutRegion")))) }),
			Product: (.components.schemas.Product
				| {type, properties: (.properties | with_entries(select(.key | IN("title", "slug")))) }),
			SubscriptionInvoice: (.components.schemas.SubscriptionInvoice
				| {type, properties: (.properties | with_entries(select(.key | IN("id")))) })
		}}
	}' "$1" > payments/openapi.subset.json
}

subset_indexer() {
	jq '{
		openapi, info,
		paths: {
			"/User/{email}": {
				get: (.paths["/User/{email}"].get
					| .operationId = "GetUser"
					| .responses["200"].content |= {"application/json": .["application/json"]})
			}
		},
		components: {schemas: {GoogleUser: (.components.schemas.GoogleUser
			| {type, properties: (.properties | with_entries(select(.key | IN("id", "email")))) })}}
	}' "$1" > indexer/openapi.subset.json
}

if [[ $# -ge 1 && -n "$1" ]]; then subset_payments "$1"; fi
if [[ $# -ge 2 && -n "$2" ]]; then subset_indexer "$2"; fi
if [[ $# -ge 3 && -n "$3" ]]; then
	{
		echo "# Feedback's copy of BazaarPro-API docs/internal-api.openapi.yaml (only the"
		echo "# operations Feedback calls). Refresh with clients/generate.sh."
		grep -v '^#' "$3"
	} > bazaarpro/openapi.subset.yaml
fi

for service in payments indexer bazaarpro; do
	go run "github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@${OAPI_CODEGEN_VERSION}" \
		-config "${service}/oapi-codegen.yaml" "${service}"/openapi.subset.*
done
