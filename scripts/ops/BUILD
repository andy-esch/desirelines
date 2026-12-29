shell_sources()

files(
    name="gcp_env_fixture",
    sources=["_gcp_env.sh"],
)

python_sources(
    name="ops0",
)

python_tests(
    name="tests",
    # These tests load hyphenated scripts by path, so Pants can't infer the
    # dependency from imports. Without it the script is missing from the sandbox.
    dependencies=[
        "scripts/ops/check-strava-sports.py:ops0",
        "scripts/ops/count-unstamped-goals.py:ops0",
    ],
    overrides={
        "test_dlq_replay.py": {
            "dependencies": [
                "schemas/test-fixtures:activity_ownership_fixture",
                "schemas/test-fixtures:deletion_ownership_fixture",
                "schemas/test-fixtures:account_deletion_fixture",
            ],
        },
    },
)
