// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

export { LedgerCore, type LedgerCoreOptions } from "./client.js";
export { Money } from "./money.js";
export {
  LedgerCoreError,
  AuthenticationError,
  ConnectionError,
  ERROR_CODES,
  type ErrorCode,
} from "./errors.js";
export {
  verifySignature,
  SIGNATURE_HEADER,
  DEFAULT_TOLERANCE_SECONDS,
  type VerifySignatureOptions,
} from "./webhook-signature.js";
export type * from "./types.js";
