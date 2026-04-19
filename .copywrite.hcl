schema_version = 1

project {
  license          = "Apache-2.0"
  copyright_holder = "Mykola Marzhan"

  header_ignore = [
    ".worktrees/**",
    ".claude/worktrees/**",
    "bin/**",
    "spec/**",
    ".git/**",
    "go.mod",
    "go.sum",
    "cover.out",
    ".gitignore",
    ".cursorrules",
    ".golangci.yml",
    "test/workload-image/Dockerfile",
    "deploy/clusterrole-node.yaml",
    "deploy/csi.meshstor.io_meshstor*.yaml"
  ]
}
