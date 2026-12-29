python_tests(
    name="tests",
    resolve="stravapipe",
    overrides={
        "test_deletion_service_app.py": {
            "dependencies": [
                "schemas/test-fixtures:account_deletion_fixture",
                "schemas/test-fixtures:deletion_ownership_fixture",
            ],
        },
        "test_postgres_writer_app.py": {
            "dependencies": ["schemas/test-fixtures:activity_ownership_fixture"],
        },
    },
)

python_test_utils(
    name="test_utils",
    resolve="stravapipe",
)
