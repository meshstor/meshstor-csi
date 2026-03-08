#!/bin/sh
# Copyright 2026 Mykola Marzhan
# SPDX-License-Identifier: Apache-2.0

#
# Test: restart the CSI controller pod.
# Verifies that a controller failover does not interrupt workload I/O.

. "$(dirname "$0")/lib.sh"
init_test

run_disruption_test "controller" restart_csi_controller
