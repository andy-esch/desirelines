# Root BUILD file for Pants
# No project-wide targets needed — dependencies are declared per-package.
# Root pyproject.toml uses [dependency-groups] which Pants reads via PEP 735
# support (2.31+). Package-level deps are in packages/stravapipe/BUILD.

files(
    name="deauth_inventory_sources",
    sources=[
        "firestore.rules",
        "packages/web/src/services/userConfigService.ts",
        "packages/web/src/services/userProfileService.ts",
        "terraform/modules/desirelines/*.tf",
    ],
)
