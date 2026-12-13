#pragma once

#include "orb_codec.hpp"

#include <cstdint>
#include <memory>
#include <string>
#include <vector>

namespace numan::vision {

struct CandidateHit {
    std::int64_t blob_id = 0;
    int matched_descriptors = 0;
    int best_hamming = 256;
    double mean_hamming = 256.0;
};

// Interchangeable binary descriptor index interface (Faiss binary Hamming vs Inverted LSH index).
class IBinaryDescriptorIndex {
public:
    virtual ~IBinaryDescriptorIndex() = default;
    virtual std::string backend_name() const = 0;
    virtual void add_blob(std::int64_t blob_id, const std::vector<ORBKeypointRecord>& keypoints) = 0;
    virtual void clear() = 0;
    virtual std::vector<CandidateHit> search_candidates(
        const std::vector<ORBKeypointRecord>& query_keypoints,
        int top_k_blobs,
        int max_hamming_distance = 64) const = 0;
    virtual std::size_t indexed_blob_count() const = 0;
    virtual std::size_t indexed_descriptor_count() const = 0;
    virtual bool save_to_disk(const std::string& path) const = 0;
    virtual bool load_from_disk(const std::string& path) = 0;
};

int hamming_distance_256(const std::array<std::uint8_t, 32>& a, const std::array<std::uint8_t, 32>& b);

std::unique_ptr<IBinaryDescriptorIndex> create_binary_index(const std::string& backend_name);

} // namespace numan::vision
