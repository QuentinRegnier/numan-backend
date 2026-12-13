#include "config.hpp"

#include <algorithm>
#include <cstdlib>
#include <sstream>

namespace numan::vision {

namespace {

std::string get_env_str(const char* name, const std::string& fallback = "") {
    const char* v = std::getenv(name);
    if (!v || !*v) {
        return fallback;
    }
    return std::string(v);
}

std::string trim(const std::string& s) {
    const auto start = s.find_first_not_of(" \t\r\n");
    if (start == std::string::npos) return "";
    const auto end = s.find_last_not_of(" \t\r\n");
    return s.substr(start, end - start + 1);
}

int get_env_int(const char* name, int fallback) {
    const std::string v = trim(get_env_str(name));
    if (v.empty()) return fallback;
    try {
        return std::stoi(v);
    } catch (...) {
        return fallback;
    }
}

double get_env_double(const char* name, double fallback) {
    const std::string v = trim(get_env_str(name));
    if (v.empty()) return fallback;
    try {
        return std::stod(v);
    } catch (...) {
        return fallback;
    }
}

} // namespace

std::unordered_map<std::string, std::string> parse_key_ring(const std::string& raw) {
    std::unordered_map<std::string, std::string> keys;
    std::stringstream ss(raw);
    std::string item;
    while (std::getline(ss, item, ',')) {
        item = trim(item);
        if (item.empty()) continue;
        const auto pos = item.find(':');
        if (pos == std::string::npos || pos == 0 || pos + 1 >= item.size()) continue;
        const std::string kid = trim(item.substr(0, pos));
        const std::string sec = trim(item.substr(pos + 1));
        if (!kid.empty() && sec.size() >= 16) {
            keys.emplace(kid, sec);
        }
    }
    return keys;
}

WorkerConfig load_config_from_env() {
    WorkerConfig cfg;
    cfg.port = get_env_int("PORT", 8090);
    cfg.nvme_index_dir = get_env_str("NVME_INDEX_DIR", "/var/lib/numan-vision");
    cfg.index_backend = get_env_str("VISION_INDEX_BACKEND",
#ifdef NUMAN_WITH_FAISS
        "faiss"
#else
        "inverted"
#endif
    );
    cfg.orb_max_keypoints = std::max(100, get_env_int("VISION_ORB_MAX_KEYPOINTS", 1000));
    cfg.lowe_ratio = get_env_double("VISION_ORB_LOWE_RATIO", 0.75);
    cfg.ransac_reproj_threshold = get_env_double("VISION_RANSAC_REPROJ_THRESHOLD", 5.0);

    cfg.minio_endpoint = get_env_str("MINIO_ENDPOINT", "");
    cfg.minio_bucket = get_env_str("MINIO_BUCKET_NAME", "numan-private");
    cfg.minio_access_key = get_env_str("MINIO_ACCESS_KEY", "");
    cfg.minio_secret_key = get_env_str("MINIO_SECRET_KEY", "");
    cfg.minio_region = get_env_str("MINIO_REGION", "us-east-1");
    const std::string ssl = get_env_str("MINIO_USE_SSL", "false");
    cfg.minio_use_ssl = (ssl == "true" || ssl == "1");
    cfg.orb_s3_archive_prefix = get_env_str("VISION_S3_ORB_ARCHIVE_PREFIX", "orb-archive/v1/");

    cfg.signing_keys = parse_key_ring(get_env_str("VISION_WORKER_SIGNING_KEYS", ""));
    const auto ingest_ring = parse_key_ring(get_env_str("VISION_WORKER_INGEST_KEYS", ""));
    if (!ingest_ring.empty()) {
        cfg.ingest_key_id = ingest_ring.begin()->first;
        cfg.ingest_secret = ingest_ring.begin()->second;
    }
    cfg.worker_ingest_url = get_env_str("WORKER_INGEST_URL", "");
    return cfg;
}

} // namespace numan::vision
