schema_version = 1

project {
  license          = "Apache-2.0"
  copyright_holder = "Mykola Marzhan"

  header_ignore = [
    ".worktrees/**",
    ".claude/worktrees/**",
    "bin/**",
    "spec/**",
    "docs/**",
    ".git/**",
    "go.mod",
    "go.sum",
    "cover.out",
    ".gitignore",
    ".cursorrules",
    ".golangci.yml",
    "test/workload-image/Dockerfile",
    "config/rbac/clusterrole-node.yaml",
    "config/crd/csi.meshstor.io_meshstor*.yaml",
    "charts/meshstor-csi/templates/**",
    "charts/meshstor-csi/.helmignore"
  ]
}
