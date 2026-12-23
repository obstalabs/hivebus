package policy

import (
	"github.com/obstalabs/hivebus/internal/licensing"
	"github.com/obstalabs/hivebus/internal/model"
)

// EditionBoundary keeps pricing boundaries structural instead of aspirational.
// WO-4: states the edition split as data, not prose
type EditionBoundary struct {
	OpenSourceRepo           string                `json:"open_source_repo"`
	CommercialRepo           string                `json:"commercial_repo"`
	RepoByTier               map[model.Tier]string `json:"repo_by_tier"`
	DeploymentTierBoundary   bool                  `json:"deployment_tier_boundary"`
	DeploymentRule           string                `json:"deployment_rule"`
	Billing                  BillingContract       `json:"billing"`
	TierPositioningByTier    map[model.Tier]string `json:"tier_positioning_by_tier"`
	SupportedDeploymentModes []string              `json:"supported_deployment_modes"`
}

// BillingContract describes Hivebus expectations for the shared billing service.
// WO-42: what the shared billing service must provide
type BillingContract struct {
	RequiredForCoreRuntime bool     `json:"required_for_core_runtime"`
	LicensePrefix          string   `json:"license_prefix"`
	VerifyKeyEnv           string   `json:"verify_key_env"`
	ProductEntitlement     string   `json:"product_entitlement"`
	EntitlementField       string   `json:"entitlement_field"`
	ProductListField       string   `json:"product_list_field"`
	CheckoutEndpoint       string   `json:"checkout_endpoint"`
	LicenseEndpoint        string   `json:"license_endpoint"`
	PortalEndpoint         string   `json:"portal_endpoint"`
	RejectedLegacyPrefixes []string `json:"rejected_legacy_prefixes"`
}

// WO-4: each tier is owned by exactly one repository
var repoByTier = map[model.Tier]string{
	model.TierFree:       "hivebus",
	model.TierPro:        "hivebus-pro",
	model.TierTeams:      "hivebus-pro",
	model.TierEnterprise: "hivebus-pro",
}

// Boundary returns the repository split for free vs commercial editions.
// WO-4: the free and commercial repository split
func Boundary() EditionBoundary {
	return EditionBoundary{
		OpenSourceRepo:         "hivebus",
		CommercialRepo:         "hivebus-pro",
		DeploymentTierBoundary: false,
		DeploymentRule:         "deployment location is flexible; edition boundaries follow coordination and policy complexity instead of local, Fly, VPS, or private infrastructure choices",
		Billing: BillingContract{
			RequiredForCoreRuntime: false,
			LicensePrefix:          licensing.LicensePrefix,
			VerifyKeyEnv:           licensing.VerifyKeyEnv,
			ProductEntitlement:     licensing.ProductName,
			EntitlementField:       "entitlements[]",
			ProductListField:       "products[]",
			CheckoutEndpoint:       "/v1/billing/checkout",
			LicenseEndpoint:        "/v1/billing/license",
			PortalEndpoint:         "/v1/billing/portal",
			RejectedLegacyPrefixes: []string{"hb_"},
		},
		RepoByTier: map[model.Tier]string{
			model.TierFree:       repoByTier[model.TierFree],
			model.TierPro:        repoByTier[model.TierPro],
			model.TierTeams:      repoByTier[model.TierTeams],
			model.TierEnterprise: repoByTier[model.TierEnterprise],
		},
		TierPositioningByTier: map[model.Tier]string{
			model.TierFree:       "self-hostable protocol core and canonical workledger bridge",
			model.TierPro:        "single-tenant coordination and commercial runtime features on any deployment target",
			model.TierTeams:      "shared coordination surfaces, multi-operator policy, and team-scale routing",
			model.TierEnterprise: "corporate controls, compliance boundaries, and enterprise governance",
		},
		SupportedDeploymentModes: []string{
			"local",
			"fly",
			"vps",
			"private-infrastructure",
		},
	}
}

// RepoForTier returns the repository that owns the given tier.
// WO-4: looks up the owning repository
func RepoForTier(tier model.Tier) string {
	return repoByTier[tier]
}
