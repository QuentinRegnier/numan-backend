#pragma once

#include <cstdint>
#include <string>
#include <unordered_map>

namespace numan::vision {

std::string sha256_hex(const std::string& data);
std::string hmac_sha256_hex(const std::string& secret, const std::string& data);
bool constant_time_equals(const std::string& a, const std::string& b);
std::string generate_hex_nonce(std::size_t num_bytes = 16);

// Verifies inbound Go -> Vision worker request headers (`X-Vision-Timestamp`, `X-Vision-Signature`).
// Signature = HMAC-SHA256(secret, timestamp + "." + body).
bool verify_inbound_vision_hmac(
    const std::unordered_map<std::string, std::string>& signing_keys,
    const std::string& timestamp_header,
    const std::string& signature_header,
    const std::string& body,
    std::int64_t now_unix_sec,
    std::int64_t max_skew_sec = 60);

// Builds outbound Vision -> Go :8081 canonical v1 signature input:
// v1\n<METHOD>\n<PATH>\n<KID>\n<TS>\n<NONCE>\n<BODY_SHA256>
std::string build_outbound_ingest_signature(
    const std::string& secret,
    const std::string& method,
    const std::string& path,
    const std::string& key_id,
    const std::string& timestamp,
    const std::string& nonce,
    const std::string& body_sha256_hex);

} // namespace numan::vision
