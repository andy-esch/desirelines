shell_sources()

# The tests run these scripts with bash by path, which Pants cannot infer.
files(
    name="scripts",
    sources=["connect.sh", "jdbc-url.sh", "migrate.sh"],
)

python_tests(
    name="tests",
    resolve="stravapipe",
    dependencies=[":scripts"],
)
