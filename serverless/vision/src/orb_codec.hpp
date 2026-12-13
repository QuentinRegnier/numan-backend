#pragma once

#include <array>
#include <cstdint>
#include <string>
#include <vector>

namespace numan::vision {

struct ORBKeypointRecord {
    float x = 0.0f;
    float y = 0.0f;
    float size = 0.0f;
    float angle = 0.0f;
    std::int32_t octave = 0;
    std::array<std::uint8_t, 32> descriptor{}; // 256-bit ORB descriptor
};

struct ORBFeatureBlob {
    std::int64_t blob_id = 0;
    std::string sha256;
    std::vector<ORBKeypointRecord> keypoints;
};

// Binary format:
// [4B magic "NORB"][2B version=1][2B reserved][8B blob_id][4B count]
// Followed by `count` records of: 4B x, 4B y, 4B size, 4B angle, 4B octave, 32B descriptor (52B each).
std::vector<std::uint8_t> serialize_orb_features(const ORBFeatureBlob& blob);
bool deserialize_orb_features(const std::vector<std::uint8_t>& bytes, ORBFeatureBlob& out);

// Builds deterministic relative path: orb/v1/<aa>/<bb>/<sha256>.orb
std::string build_orb_relative_path(const std::string& sha256_hex);

// Atomically writes `.orb` file to `<nvme_dir>/<rel_path>` (temp + rename).
bool write_orb_file_atomic(const std::string& nvme_dir, const std::string& rel_path, const std::vector<std::uint8_t>& bytes);
bool read_orb_file(const std::string& nvme_dir, const std::string& rel_path, std::vector<std::uint8_t>& out_bytes);

} // namespace numan::vision
