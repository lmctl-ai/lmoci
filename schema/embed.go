// SPDX-License-Identifier: MIT

package schema

import _ "embed"

// Operations is the OCI host schema served by lmoci oci --lmcode-schema.
//
//go:embed oci-operations.dsl.json
var Operations []byte
