#pragma once

#include <cstdint>
#include <string>
#include <unordered_map>

namespace numan::vision {

struct WorkerConfig {
    int port = 8090;
    std::string nvme_index_dir = "/var/lib/numan-vision";
    std::string index_backend = "inverted"; // "faiss" | "inverted"
    int orb_max_keypoints = 1000;
    double lowe_ratio = 0.75;
    double ransac_reproj_threshold = 5.0;

    // Read-only minio-hot S3 credentials
    std::string minio_endpoint;
    std::string minio_bucket = "numan-private";
    std::string minio_access_key;
    std::string minio_secret_key;
    std::string minio_region = "us-east-1";
    bool minio_use_ssl = false;

    // Optional S3 ORB archive backup prefix (empty disables archive upload)
    std::string orb_s3_archive_prefix = "orb-archive/v1/";

    // Dedicated HMAC keys (NEVER JWT / general HMAC / Legal Vault)
    std::unordered_map<std::string, std::string> signing_keys; // Go -> Vision
    std::string ingest_key_id;                                 // Vision -> Go :8081
    std::string ingest_secret;
    std::string worker_ingest_url; // e.g. http://numan-worker-ingest:8081
};

WorkerConfig load_config_from_env();
std::unordered_map<std::string, std::string> parse_key_ring(const std::string& raw);

} // namespace numan::vision
