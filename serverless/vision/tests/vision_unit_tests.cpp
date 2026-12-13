#include "binary_index.hpp"
#include "config.hpp"
#include "hmac_auth.hpp"
#include "orb_codec.hpp"

#include <cassert>
#include <filesystem>
#include <iostream>

int main() {
    using namespace numan::vision;

    // 1. Key ring parsing & inbound HMAC verification
    const auto ring = parse_key_ring("k1:supersecretkey123456,short:abc,k2:secondsecretkey98765");
    assert(ring.size() == 2);
    const std::string body = R"({"blob_id":42})";
    const std::string ts = "1700000000";
    const std::string sig = hmac_sha256_hex("supersecretkey123456", ts + "." + body);
    assert(verify_inbound_vision_hmac(ring, ts, sig, body, 1700000010, 60));
    assert(!verify_inbound_vision_hmac(ring, ts, sig, body, 1700000120, 60)); // stale
    assert(!verify_inbound_vision_hmac(ring, ts, "deadbeef", body, 1700000010, 60)); // bad sig

    // 2. ORB binary codec & atomic NVMe write/read
    ORBFeatureBlob feat;
    feat.blob_id = 777;
    feat.sha256 = std::string(64, 'a');
    for (int i = 0; i < 16; ++i) {
        ORBKeypointRecord kp{};
        kp.x = static_cast<float>(i * 10);
        kp.y = static_cast<float>(i * 5);
        kp.size = 31.0f;
        kp.angle = 45.0f;
        kp.octave = 0;
        kp.descriptor.fill(static_cast<std::uint8_t>(i));
        feat.keypoints.push_back(kp);
    }
    const auto raw = serialize_orb_features(feat);
    ORBFeatureBlob decoded;
    assert(deserialize_orb_features(raw, decoded));
    assert(decoded.blob_id == 777);
    assert(decoded.keypoints.size() == 16);
    assert(decoded.keypoints[3].descriptor[0] == 3);

    const std::string tmp_dir = (std::filesystem::temp_directory_path() / "numan_vision_test").string();
    const std::string rel = build_orb_relative_path(feat.sha256);
    assert(write_orb_file_atomic(tmp_dir, rel, raw));
    std::vector<std::uint8_t> loaded;
    assert(read_orb_file(tmp_dir, rel, loaded));
    assert(loaded == raw);

    // 3. Inverted binary descriptor index search & disk snapshot
    auto idx = create_binary_index("inverted");
    idx->add_blob(777, feat.keypoints);
    assert(idx->indexed_blob_count() == 1);
    assert(idx->indexed_descriptor_count() == 16);

    const auto hits = idx->search_candidates(feat.keypoints, 10, 32);
    assert(!hits.empty());
    assert(hits[0].blob_id == 777);
    assert(hits[0].matched_descriptors == 16);
    assert(hits[0].best_hamming == 0);

    const std::string snap = tmp_dir + "/idx.bin";
    assert(idx->save_to_disk(snap));
    auto idx2 = create_binary_index("inverted");
    assert(idx2->load_from_disk(snap));
    assert(idx2->indexed_blob_count() == 1);
    std::filesystem::remove_all(tmp_dir);

    std::cout << "vision_unit_tests: ALL PASSED" << std::endl;
    return 0;
}
