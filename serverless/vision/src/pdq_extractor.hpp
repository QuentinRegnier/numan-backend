#pragma once

#include <cstdint>
#include <string>
#include <vector>

namespace numan::vision {

struct PDQOutput {
    std::string pdq_hash_hex; // 64 lowercase hex chars (256 bits)
    int quality = 0;          // 0..100
    std::string algo_version = "pdq-v1";
};

bool compute_pdq_from_image_bytes(const std::vector<std::uint8_t>& image_bytes, PDQOutput& out, std::string& err_out);

} // namespace numan::vision
