#include "binary_index.hpp"

#include <algorithm>
#include <bit>
#include <cstring>
#include <fstream>
#include <mutex>
#include <shared_mutex>
#include <unordered_map>
#include <unordered_set>

#ifdef NUMAN_WITH_FAISS
#include <faiss/IndexBinaryFlat.h>
#include <faiss/index_io.h>
#endif

namespace numan::vision {

int hamming_distance_256(const std::array<std::uint8_t, 32>& a, const std::array<std::uint8_t, 32>& b) {
    int dist = 0;
    for (int i = 0; i < 4; ++i) {
        std::uint64_t wa = 0;
        std::uint64_t wb = 0;
        std::memcpy(&wa, a.data() + i * 8, 8);
        std::memcpy(&wb, b.data() + i * 8, 8);
        dist += std::popcount(wa ^ wb);
    }
    return dist;
}

namespace {

// Multi-table 16-bit LSH inverted index over 256-bit ORB descriptors (4 orthogonal bands).
// Fast, zero-dependency, directly benchmarkable against Faiss IndexBinaryFlat/IVF.
class InvertedBinaryIndex final : public IBinaryDescriptorIndex {
public:
    static constexpr int kNumTables = 4;

    std::string backend_name() const override { return "inverted"; }

    void add_blob(std::int64_t blob_id, const std::vector<ORBKeypointRecord>& keypoints) override {
        std::unique_lock lock(mu_);
        blobs_.insert(blob_id);
        for (const auto& kp : keypoints) {
            const std::uint32_t entry_idx = static_cast<std::uint32_t>(entries_.size());
            entries_.push_back(Entry{blob_id, kp.descriptor});
            for (int t = 0; t < kNumTables; ++t) {
                const std::uint16_t bucket = extract_band(kp.descriptor, t);
                tables_[t][bucket].push_back(entry_idx);
            }
        }
    }

    void clear() override {
        std::unique_lock lock(mu_);
        entries_.clear();
        blobs_.clear();
        for (auto& tbl : tables_) {
            tbl.clear();
        }
    }

    std::vector<CandidateHit> search_candidates(
        const std::vector<ORBKeypointRecord>& query_keypoints,
        int top_k_blobs,
        int max_hamming_distance) const override {
        std::shared_lock lock(mu_);
        if (query_keypoints.empty() || entries_.empty() || top_k_blobs <= 0) {
            return {};
        }

        struct Accum {
            int matches = 0;
            int best = 256;
            int sum = 0;
        };
        std::unordered_map<std::int64_t, Accum> votes;
        std::vector<std::uint32_t> seen_entries;
        seen_entries.reserve(256);

        for (const auto& q : query_keypoints) {
            seen_entries.clear();
            for (int t = 0; t < kNumTables; ++t) {
                const std::uint16_t bucket = extract_band(q.descriptor, t);
                const auto it = tables_[t].find(bucket);
                if (it == tables_[t].end()) continue;
                const auto& posting = it->second;
                // Cap posting traversal for ultra-common visual words to keep latency bounded.
                const std::size_t cap = std::min<std::size_t>(posting.size(), 512);
                for (std::size_t i = 0; i < cap; ++i) {
                    seen_entries.push_back(posting[i]);
                }
            }
            if (seen_entries.empty()) continue;
            std::sort(seen_entries.begin(), seen_entries.end());
            seen_entries.erase(std::unique(seen_entries.begin(), seen_entries.end()), seen_entries.end());

            // Track best match per blob for this query descriptor (1 vote per blob per keypoint).
            std::unordered_map<std::int64_t, int> best_for_q;
            for (std::uint32_t idx : seen_entries) {
                const auto& e = entries_[idx];
                const int d = hamming_distance_256(q.descriptor, e.desc);
                if (d <= max_hamming_distance) {
                    auto [bit, inserted] = best_for_q.emplace(e.blob_id, d);
                    if (!inserted && d < bit->second) {
                        bit->second = d;
                    }
                }
            }
            for (const auto& [blob_id, d] : best_for_q) {
                auto& acc = votes[blob_id];
                acc.matches += 1;
                acc.sum += d;
                if (d < acc.best) acc.best = d;
            }
        }

        std::vector<CandidateHit> hits;
        hits.reserve(votes.size());
        for (const auto& [blob_id, acc] : votes) {
            hits.push_back(CandidateHit{
                blob_id,
                acc.matches,
                acc.best,
                static_cast<double>(acc.sum) / static_cast<double>(std::max(acc.matches, 1)),
            });
        }
        std::sort(hits.begin(), hits.end(), [](const CandidateHit& a, const CandidateHit& b) {
            if (a.matched_descriptors != b.matched_descriptors) {
                return a.matched_descriptors > b.matched_descriptors;
            }
            return a.mean_hamming < b.mean_hamming;
        });
        if (static_cast<int>(hits.size()) > top_k_blobs) {
            hits.resize(static_cast<std::size_t>(top_k_blobs));
        }
        return hits;
    }

    std::size_t indexed_blob_count() const override {
        std::shared_lock lock(mu_);
        return blobs_.size();
    }

    std::size_t indexed_descriptor_count() const override {
        std::shared_lock lock(mu_);
        return entries_.size();
    }

    bool save_to_disk(const std::string& path) const override {
        std::shared_lock lock(mu_);
        std::ofstream ofs(path, std::ios::binary | std::ios::trunc);
        if (!ofs) return false;
        const std::uint64_t n = entries_.size();
        ofs.write(reinterpret_cast<const char*>(&n), sizeof(n));
        for (const auto& e : entries_) {
            ofs.write(reinterpret_cast<const char*>(&e.blob_id), sizeof(e.blob_id));
            ofs.write(reinterpret_cast<const char*>(e.desc.data()), 32);
        }
        return ofs.good();
    }

    bool load_from_disk(const std::string& path) override {
        std::ifstream ifs(path, std::ios::binary);
        if (!ifs) return false;
        std::uint64_t n = 0;
        ifs.read(reinterpret_cast<char*>(&n), sizeof(n));
        if (!ifs.good()) return false;

        std::unique_lock lock(mu_);
        entries_.clear();
        blobs_.clear();
        for (auto& tbl : tables_) tbl.clear();
        entries_.reserve(static_cast<std::size_t>(n));

        for (std::uint64_t i = 0; i < n; ++i) {
            Entry e{};
            ifs.read(reinterpret_cast<char*>(&e.blob_id), sizeof(e.blob_id));
            ifs.read(reinterpret_cast<char*>(e.desc.data()), 32);
            if (!ifs.good()) return false;
            const std::uint32_t idx = static_cast<std::uint32_t>(entries_.size());
            entries_.push_back(e);
            blobs_.insert(e.blob_id);
            for (int t = 0; t < kNumTables; ++t) {
                tables_[t][extract_band(e.desc, t)].push_back(idx);
            }
        }
        return true;
    }

private:
    struct Entry {
        std::int64_t blob_id = 0;
        std::array<std::uint8_t, 32> desc{};
    };

    static std::uint16_t extract_band(const std::array<std::uint8_t, 32>& desc, int table_idx) {
        const std::size_t byte_off = static_cast<std::size_t>(table_idx * 2);
        return static_cast<std::uint16_t>(desc[byte_off]) |
               (static_cast<std::uint16_t>(desc[byte_off + 1]) << 8);
    }

    mutable std::shared_mutex mu_;
    std::vector<Entry> entries_;
    std::unordered_set<std::int64_t> blobs_;
    std::unordered_map<std::uint16_t, std::vector<std::uint32_t>> tables_[kNumTables];
};

#ifdef NUMAN_WITH_FAISS
class FaissBinaryIndex final : public IBinaryDescriptorIndex {
public:
    FaissBinaryIndex() : index_(256) {}

    std::string backend_name() const override { return "faiss"; }

    void add_blob(std::int64_t blob_id, const std::vector<ORBKeypointRecord>& keypoints) override {
        if (keypoints.empty()) return;
        std::unique_lock lock(mu_);
        std::vector<std::uint8_t> flat(keypoints.size() * 32);
        for (std::size_t i = 0; i < keypoints.size(); ++i) {
            std::memcpy(flat.data() + i * 32, keypoints[i].descriptor.data(), 32);
            descriptor_to_blob_.push_back(blob_id);
        }
        index_.add(static_cast<faiss::idx_t>(keypoints.size()), flat.data());
        blobs_.insert(blob_id);
    }

    void clear() override {
        std::unique_lock lock(mu_);
        index_.reset();
        descriptor_to_blob_.clear();
        blobs_.clear();
    }

    std::vector<CandidateHit> search_candidates(
        const std::vector<ORBKeypointRecord>& query_keypoints,
        int top_k_blobs,
        int max_hamming_distance) const override {
        std::shared_lock lock(mu_);
        if (query_keypoints.empty() || index_.ntotal == 0 || top_k_blobs <= 0) {
            return {};
        }

        const int k_nn = std::min<int>(8, static_cast<int>(index_.ntotal));
        std::vector<std::uint8_t> qflat(query_keypoints.size() * 32);
        for (std::size_t i = 0; i < query_keypoints.size(); ++i) {
            std::memcpy(qflat.data() + i * 32, query_keypoints[i].descriptor.data(), 32);
        }
        std::vector<std::int32_t> distances(query_keypoints.size() * static_cast<std::size_t>(k_nn));
        std::vector<faiss::idx_t> labels(query_keypoints.size() * static_cast<std::size_t>(k_nn));
        index_.search(static_cast<faiss::idx_t>(query_keypoints.size()), qflat.data(), k_nn, distances.data(), labels.data());

        struct Accum {
            int matches = 0;
            int best = 256;
            int sum = 0;
        };
        std::unordered_map<std::int64_t, Accum> votes;
        for (std::size_t qi = 0; qi < query_keypoints.size(); ++qi) {
            std::unordered_map<std::int64_t, int> best_for_q;
            for (int j = 0; j < k_nn; ++j) {
                const std::size_t pos = qi * static_cast<std::size_t>(k_nn) + static_cast<std::size_t>(j);
                const faiss::idx_t lbl = labels[pos];
                const int d = distances[pos];
                if (lbl < 0 || static_cast<std::size_t>(lbl) >= descriptor_to_blob_.size() || d > max_hamming_distance) {
                    continue;
                }
                const std::int64_t blob_id = descriptor_to_blob_[static_cast<std::size_t>(lbl)];
                auto [it, inserted] = best_for_q.emplace(blob_id, d);
                if (!inserted && d < it->second) it->second = d;
            }
            for (const auto& [blob_id, d] : best_for_q) {
                auto& acc = votes[blob_id];
                acc.matches += 1;
                acc.sum += d;
                if (d < acc.best) acc.best = d;
            }
        }

        std::vector<CandidateHit> hits;
        hits.reserve(votes.size());
        for (const auto& [blob_id, acc] : votes) {
            hits.push_back(CandidateHit{
                blob_id,
                acc.matches,
                acc.best,
                static_cast<double>(acc.sum) / static_cast<double>(std::max(acc.matches, 1)),
            });
        }
        std::sort(hits.begin(), hits.end(), [](const CandidateHit& a, const CandidateHit& b) {
            if (a.matched_descriptors != b.matched_descriptors) {
                return a.matched_descriptors > b.matched_descriptors;
            }
            return a.mean_hamming < b.mean_hamming;
        });
        if (static_cast<int>(hits.size()) > top_k_blobs) {
            hits.resize(static_cast<std::size_t>(top_k_blobs));
        }
        return hits;
    }

    std::size_t indexed_blob_count() const override {
        std::shared_lock lock(mu_);
        return blobs_.size();
    }

    std::size_t indexed_descriptor_count() const override {
        std::shared_lock lock(mu_);
        return static_cast<std::size_t>(index_.ntotal);
    }

    bool save_to_disk(const std::string& path) const override {
        std::shared_lock lock(mu_);
        try {
            faiss::write_index_binary(&index_, path.c_str());
            std::ofstream ofs(path + ".meta", std::ios::binary | std::ios::trunc);
            if (!ofs) return false;
            const std::uint64_t n = descriptor_to_blob_.size();
            ofs.write(reinterpret_cast<const char*>(&n), sizeof(n));
            ofs.write(reinterpret_cast<const char*>(descriptor_to_blob_.data()),
                      static_cast<std::streamsize>(n * sizeof(std::int64_t)));
            return ofs.good();
        } catch (...) {
            return false;
        }
    }

    bool load_from_disk(const std::string& path) override {
        std::unique_lock lock(mu_);
        try {
            std::unique_ptr<faiss::IndexBinary> loaded(faiss::read_index_binary(path.c_str()));
            auto* flat = dynamic_cast<faiss::IndexBinaryFlat*>(loaded.get());
            if (!flat) return false;
            std::ifstream ifs(path + ".meta", std::ios::binary);
            if (!ifs) return false;
            std::uint64_t n = 0;
            ifs.read(reinterpret_cast<char*>(&n), sizeof(n));
            std::vector<std::int64_t> mapping(static_cast<std::size_t>(n));
            ifs.read(reinterpret_cast<char*>(mapping.data()),
                     static_cast<std::streamsize>(n * sizeof(std::int64_t)));
            if (!ifs.good()) return false;
            index_ = std::move(*flat);
            descriptor_to_blob_ = std::move(mapping);
            blobs_.clear();
            for (auto id : descriptor_to_blob_) blobs_.insert(id);
            return true;
        } catch (...) {
            return false;
        }
    }

private:
    mutable std::shared_mutex mu_;
    faiss::IndexBinaryFlat index_;
    std::vector<std::int64_t> descriptor_to_blob_;
    std::unordered_set<std::int64_t> blobs_;
};
#endif

} // namespace

std::unique_ptr<IBinaryDescriptorIndex> create_binary_index(const std::string& backend_name) {
#ifdef NUMAN_WITH_FAISS
    if (backend_name == "faiss") {
        return std::make_unique<FaissBinaryIndex>();
    }
#else
    (void)backend_name;
#endif
    return std::make_unique<InvertedBinaryIndex>();
}

} // namespace numan::vision
