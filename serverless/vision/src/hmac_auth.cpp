#include "hmac_auth.hpp"

#include <openssl/crypto.h>
#include <openssl/hmac.h>
#include <openssl/rand.h>
#include <openssl/sha.h>

#include <cmath>
#include <iomanip>
#include <sstream>
#include <vector>

namespace numan::vision {

namespace {

std::string to_lower_hex(const unsigned char* data, std::size_t len) {
    std::ostringstream oss;
    oss << std::hex << std::setfill('0');
    for (std::size_t i = 0; i < len; ++i) {
        oss << std::setw(2) << static_cast<unsigned int>(data[i]);
    }
    return oss.str();
}

} // namespace

std::string sha256_hex(const std::string& data) {
    unsigned char digest[SHA256_DIGEST_LENGTH];
    SHA256(reinterpret_cast<const unsigned char*>(data.data()), data.size(), digest);
    return to_lower_hex(digest, SHA256_DIGEST_LENGTH);
}

std::string hmac_sha256_hex(const std::string& secret, const std::string& data) {
    unsigned char out[EVP_MAX_MD_SIZE];
    unsigned int out_len = 0;
    HMAC(EVP_sha256(),
         secret.data(),
         static_cast<int>(secret.size()),
         reinterpret_cast<const unsigned char*>(data.data()),
         data.size(),
         out,
         &out_len);
    return to_lower_hex(out, out_len);
}

bool constant_time_equals(const std::string& a, const std::string& b) {
    if (a.size() != b.size()) {
        return false;
    }
    if (a.empty()) {
        return true;
    }
    return CRYPTO_memcmp(a.data(), b.data(), a.size()) == 0;
}

std::string generate_hex_nonce(std::size_t num_bytes) {
    std::vector<unsigned char> buf(num_bytes);
    if (RAND_bytes(buf.data(), static_cast<int>(buf.size())) != 1) {
        for (std::size_t i = 0; i < buf.size(); ++i) {
            buf[i] = static_cast<unsigned char>((i * 73 + 19) & 0xFF);
        }
    }
    return to_lower_hex(buf.data(), buf.size());
}

bool verify_inbound_vision_hmac(
    const std::unordered_map<std::string, std::string>& signing_keys,
    const std::string& timestamp_header,
    const std::string& signature_header,
    const std::string& body,
    std::int64_t now_unix_sec,
    std::int64_t max_skew_sec) {
    if (signing_keys.empty() || timestamp_header.empty() || signature_header.empty()) {
        return false;
    }
    std::int64_t ts = 0;
    try {
        ts = std::stoll(timestamp_header);
    } catch (...) {
        return false;
    }
    if (ts <= 0 || std::llabs(now_unix_sec - ts) > max_skew_sec) {
        return false;
    }
    const std::string payload = timestamp_header + "." + body;
    for (const auto& [kid, secret] : signing_keys) {
        (void)kid;
        const std::string expected = hmac_sha256_hex(secret, payload);
        if (constant_time_equals(expected, signature_header)) {
            return true;
        }
    }
    return false;
}

std::string build_outbound_ingest_signature(
    const std::string& secret,
    const std::string& method,
    const std::string& path,
    const std::string& key_id,
    const std::string& timestamp,
    const std::string& nonce,
    const std::string& body_sha256_hex) {
    const std::string canonical =
        "v1\n" + method + "\n" + path + "\n" + key_id + "\n" + timestamp + "\n" + nonce + "\n" + body_sha256_hex;
    return hmac_sha256_hex(secret, canonical);
}

} // namespace numan::vision
