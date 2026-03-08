#!/bin/sh
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: restart all CSI node pods simultaneously.
# Verifies that a cluster-wide node plugin disruption does not interrupt I/O.

. "$(dirname "$0")/lib.sh"
init_test

run_disruption_test "all-nodes" restart_all_csi_nodes
