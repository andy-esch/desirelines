shell_sources()

files(
    name="bootstrap_environment_fixture",
    sources=["bootstrap-environment.sh"],
)

python_tests(
    name="tests",
    resolve="stravapipe",
    dependencies=[":bootstrap_environment_fixture"],
)
