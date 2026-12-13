shell_sources()

files(
    name="bootstrap_fixture",
    sources=["bootstrap-environment.sh", "bootstrap-terraform-sa.sh"],
)

python_tests(
    name="tests",
    resolve="stravapipe",
    dependencies=[":bootstrap_fixture"],
)
