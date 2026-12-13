#pragma once

#include "config.hpp"

#include <cstdint>
#include <string>
#include <vector>

namespace numan::vision {

// Minimal SigV4 S3 client scoped strictly to minio-hot (GET blobs, optional PUT ORB archive backup).
class S3Client {
public:
    explicit S3Client(const WorkerConfig& cfg);

    bool get_object(
        const std::string& object_key,
        std::vector<std::uint8_t>& out_bytes,
        std::string& err_out) const;
    bool put_object(
        const std::string& object_key,
        const std::vector<std::uint8_t>& bytes,
        const std::string& content_type,
        std::string& err_out) const;

private:
    WorkerConfig cfg_;
};

} // namespace numan::vision
