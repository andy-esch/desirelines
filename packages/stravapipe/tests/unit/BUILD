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
    },
)
