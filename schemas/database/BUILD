docker_image(
    name="docker",
)

resources(
    name="migrations",
    sources=["migrations/*.sql"],
)

resources(
    name="callbacks",
    sources=["callbacks/*.sql"],
)

resources(
    name="login_roles",
    sources=[
        "local/init-roles.sql",
        "scripts/grant-activity-connection-access.sql",
        "scripts/verify-rls-readiness.sql",
    ],
)

resources(
    name="local_seeds",
    sources=["local/R__*.sql"],
)
