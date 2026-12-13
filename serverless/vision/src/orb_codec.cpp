#include "orb_codec.hpp"

#include <cstring>
#include <filesystem>
#include <fstream>

namespace numan::vision {

namespace {

constexpr char kMagic[4] = {'N', 'O', 'R', 'B'};
constexpr std::uint16_t kVersion = 1;
constexpr std::size_t kHeaderSize = 20;
constexpr std::size_t kRecordSize = 52;

template <typename T>
void append_le(std::vector<std::uint8_t>& out, const T& val) {
    const auto* p = reinterpret_cast<const std::uint8_t*>(&val);
    out.insert(out.end(), p, p + sizeof(T));
}

template <typename T>
bool read_le(const std::vector<std::uint8_t>& in, std::size_t& off, T& val) {
    if (off + sizeof(T) > in.size()) return false;
    std::memcpy(&val, in.data() + off, sizeof(T));
    off += sizeof(T);
    return true;
}

} // namespace

std::vector<std::uint8_t> serialize_orb_features(const ORBFeatureBlob& blob) {
    std::vector<std::uint8_t> out;
    out.reserve(kHeaderSize + blob.keypoints.size() * kRecordSize);
    out.insert(out.end(), kMagic, kMagic + 4);
    append_le<std::uint16_t>(out, kVersion);
    append_le<std::uint16_t>(out, 0);
    append_le<std::int64_t>(out, blob.blob_id);
    append_le<std::uint32_t>(out, static_cast<std::uint32_t>(blob.keypoints.size()));

    for (const auto& kp : blob.keypoints) {
        append_le<float>(out, kp.x);
        append_le<float>(out, kp.y);
        append_le<float>(out, kp.size);
        append_le<float>(out, kp.angle);
        append_le<std::int32_t>(out, kp.octave);
        out.insert(out.end(), kp.descriptor.begin(), kp.descriptor.end());
    }
    return out;
}

bool deserialize_orb_features(const std::vector<std::uint8_t>& bytes, ORBFeatureBlob& out) {
    if (bytes.size() < kHeaderSize) return false;
    if (std::memcmp(bytes.data(), kMagic, 4) != 0) return false;

    std::size_t off = 4;
    std::uint16_t version = 0;
    std::uint16_t reserved = 0;
    std::uint32_t count = 0;
    if (!read_le(bytes, off, version) || version != kVersion) return false;
    if (!read_le(bytes, off, reserved)) return false;
    if (!read_le(bytes, off, out.blob_id)) return false;
    if (!read_le(bytes, off, count)) return false;

    if (bytes.size() != kHeaderSize + static_cast<std::size_t>(count) * kRecordSize) {
        return false;
    }

    out.keypoints.clear();
    out.keypoints.resize(count);
    for (std::uint32_t i = 0; i < count; ++i) {
        auto& kp = out.keypoints[i];
        if (!read_le(bytes, off, kp.x) ||
            !read_le(bytes, off, kp.y) ||
            !read_le(bytes, off, kp.size) ||
            !read_le(bytes, off, kp.angle) ||
            !read_le(bytes, off, kp.octave)) {
            return false;
        }
        std::memcpy(kp.descriptor.data(), bytes.data() + off, 32);
        off += 32;
    }
    return true;
}

std::string build_orb_relative_path(const std::string& sha256_hex) {
    if (sha256_hex.size() < 4) {
        return "orb/v1/00/00/" + sha256_hex + ".orb";
    }
    return "orb/v1/" + sha256_hex.substr(0, 2) + "/" + sha256_hex.substr(2, 2) + "/" + sha256_hex + ".orb";
}

bool write_orb_file_atomic(const std::string& nvme_dir, const std::string& rel_path, const std::vector<std::uint8_t>& bytes) {
    namespace fs = std::filesystem;
    if (rel_path.find("..") != std::string::npos) return false;
    const fs::path full_path = fs::path(nvme_dir) / rel_path;
    std::error_code ec;
    fs::create_directories(full_path.parent_path(), ec);
    if (ec) return false;

    const fs::path tmp_path = full_path.string() + ".tmp";
    {
        std::ofstream ofs(tmp_path, std::ios::binary | std::ios::trunc);
        if (!ofs) return false;
        ofs.write(reinterpret_cast<const char*>(bytes.data()), static_cast<std::streamsize>(bytes.size()));
        if (!ofs.good()) return false;
    }
    fs::rename(tmp_path, full_path, ec);
    return !ec;
}

bool read_orb_file(const std::string& nvme_dir, const std::string& rel_path, std::vector<std::uint8_t>& out_bytes) {
    namespace fs = std::filesystem;
    if (rel_path.find("..") != std::string::npos) return false;
    const fs::path full_path = fs::path(nvme_dir) / rel_path;
    std::ifstream ifs(full_path, std::ios::binary | std::ios::ate);
    if (!ifs) return false;
    const auto sz = ifs.tellg();
    if (sz <= 0) return false;
    out_bytes.resize(static_cast<std::size_t>(sz));
    ifs.seekg(0, std::ios::beg);
    ifs.read(reinterpret_cast<char*>(out_bytes.data()), sz);
    return ifs.good();
}

} // namespace numan::vision
