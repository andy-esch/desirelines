python_tests(
    name="tests",
    resolve="stravapipe",
    overrides={
        "test_activity_persistence_contract.py": {
            "dependencies": [
                "packages/stravapipe/tests/fixtures:test_fixtures",
                "schemas/activities:contract",
                "schemas/bigquery:schemas",
            ],
        },
        # This test reads stravapipe's source files rather than importing them,
        # so the sandbox needs them. Every module that runs in production is
        # imported, directly or not, by a Cloud Run entrypoint in cloudrun/.
        "test_span_attribute_names.py": {
            "dependencies": ["packages/stravapipe/src/stravapipe/cloudrun"],
        },
        "test_deauthorization_inventory_drift.py": {
            "dependencies": [
                "//:deauth_inventory_sources",
                "packages/apigateway:sources",
                "packages/apigateway/config:config_source",
                "packages/dispatcher:sources",
                "packages/dispatcher/config:config_source",
                "packages/shared:sources",
                "packages/shared/activityconnection:types_source",
                "packages/apigateway/internal/invitation:types_source",
                "packages/shared/stravatoken:types_source",
                "packages/stravapipe/src/stravapipe/cloudrun",
                "schemas/activities:deauth_inventory",
                "schemas/database:migrations",
            ],
        },
    },
)
