#pragma once

#include "orb_codec.hpp"

#include <cstdint>
#include <string>
#include <vector>

namespace numan::vision {

bool extract_orb_from_image_bytes(
    std::int64_t blob_id,
    const std::string& sha256_hex,
    const std::vector<std::uint8_t>& image_bytes,
    int max_keypoints,
    ORBFeatureBlob& out,
    std::string& err_out);

} // namespace numan::vision
