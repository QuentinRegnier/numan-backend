#include "binary_index.hpp"
#include "config.hpp"
#include "hmac_auth.hpp"
#include "orb_codec.hpp"
#include "orb_extractor.hpp"
#include "pdq_extractor.hpp"
#include "ransac_verifier.hpp"
#include "s3_client.hpp"

#include <httplib.h>
#include <nlohmann/json.hpp>

#include <atomic>
#include <ctime>
#include <filesystem>
#include <iostream>
#include <memory>
#include <string>
#include <vector>

using json = nlohmann::json;

namespace {

std::atomic<std::uint64_t> g_pdq_requests{0};
std::atomic<std::uint64_t> g_orb_requests{0};
std::atomic<std::uint64_t> g_search_requests{0};
std::atomic<std::uint64_t> g_ransac_requests{0};

bool authorize_request(const numan::vision::WorkerConfig& cfg, const httplib::Request& req, httplib::Response& res) {
    if (cfg.signing_keys.empty()) {
        res.status = 503;
        res.set_content(R"({"error":"vision_signing_keys_unconfigured"})", "application/json");
        return false;
    }
    const std::string ts = req.get_header_value("X-Vision-Timestamp");
    const std::string sig = req.get_header_value("X-Vision-Signature");
    if (!numan::vision::verify_inbound_vision_hmac(cfg.signing_keys, ts, sig, req.body, std::time(nullptr))) {
        res.status = 401;
        res.set_content(R"({"error":"unauthorized"})", "application/json");
        return false;
    }
    return true;
}

} // namespace

int main() {
    const auto cfg = numan::vision::load_config_from_env();
    std::filesystem::create_directories(cfg.nvme_index_dir);

    auto index = numan::vision::create_binary_index(cfg.index_backend);
    const std::string index_snapshot_path = cfg.nvme_index_dir + "/orb_index_" + index->backend_name() + ".bin";
    (void)index->load_from_disk(index_snapshot_path);

    numan::vision::S3Client s3(cfg);
    httplib::Server svr;

    svr.Get("/healthz", [](const httplib::Request&, httplib::Response& res) {
        res.set_content(R"({"status":"alive"})", "application/json");
    });

    svr.Get("/readyz", [&cfg, &index](const httplib::Request&, httplib::Response& res) {
        if (cfg.signing_keys.empty()) {
            res.status = 503;
            res.set_content(R"({"status":"not_ready"})", "application/json");
            return;
        }
        json out = {
            {"status", "ready"},
            {"index_backend", index->backend_name()},
            {"indexed_blobs", index->indexed_blob_count()},
            {"indexed_descriptors", index->indexed_descriptor_count()},
        };
        res.set_content(out.dump(), "application/json");
    });

    svr.Get("/metrics", [&index](const httplib::Request&, httplib::Response& res) {
        std::string body;
        body += "numan_vision_worker_pdq_requests_total " + std::to_string(g_pdq_requests.load()) + "\n";
        body += "numan_vision_worker_orb_requests_total " + std::to_string(g_orb_requests.load()) + "\n";
        body += "numan_vision_worker_search_requests_total " + std::to_string(g_search_requests.load()) + "\n";
        body += "numan_vision_worker_ransac_requests_total " + std::to_string(g_ransac_requests.load()) + "\n";
        body += "numan_vision_worker_indexed_blobs " + std::to_string(index->indexed_blob_count()) + "\n";
        body += "numan_vision_worker_indexed_descriptors " + std::to_string(index->indexed_descriptor_count()) + "\n";
        res.set_content(body, "text/plain; version=0.0.4");
    });

    svr.Post("/internal/vision/v1/extract/pdq", [&cfg, &s3](const httplib::Request& req, httplib::Response& res) {
        if (!authorize_request(cfg, req, res)) return;
        g_pdq_requests.fetch_add(1);
        try {
            const auto body = json::parse(req.body);
            const std::string storage_path = body.at("storage_path").get<std::string>();
            std::vector<std::uint8_t> img_bytes;
            std::string err;
            if (!s3.get_object(storage_path, img_bytes, err)) {
                res.status = 502;
                res.set_content(json{{"error", err}}.dump(), "application/json");
                return;
            }
            numan::vision::PDQOutput out;
            if (!numan::vision::compute_pdq_from_image_bytes(img_bytes, out, err)) {
                res.status = 422;
                res.set_content(json{{"error", err}}.dump(), "application/json");
                return;
            }
            res.set_content(json{
                {"pdq_hash_hex", out.pdq_hash_hex},
                {"pdq_quality", out.quality},
                {"algo_version", out.algo_version},
            }.dump(), "application/json");
        } catch (const std::exception& ex) {
            res.status = 400;
            res.set_content(json{{"error", ex.what()}}.dump(), "application/json");
        }
    });

    svr.Post("/internal/vision/v1/extract/orb", [&cfg, &s3, &index](const httplib::Request& req, httplib::Response& res) {
        if (!authorize_request(cfg, req, res)) return;
        g_orb_requests.fetch_add(1);
        try {
            const auto body = json::parse(req.body);
            const std::int64_t blob_id = body.at("blob_id").get<std::int64_t>();
            const std::string sha256 = body.at("sha256").get<std::string>();
            const std::string storage_path = body.at("storage_path").get<std::string>();
            const int max_kp = body.value("max_keypoints", cfg.orb_max_keypoints);

            std::vector<std::uint8_t> img_bytes;
            std::string err;
            if (!s3.get_object(storage_path, img_bytes, err)) {
                res.status = 502;
                res.set_content(json{{"error", err}}.dump(), "application/json");
                return;
            }

            numan::vision::ORBFeatureBlob feat;
            if (!numan::vision::extract_orb_from_image_bytes(blob_id, sha256, img_bytes, max_kp, feat, err)) {
                res.status = 422;
                res.set_content(json{{"error", err}}.dump(), "application/json");
                return;
            }

            const std::string rel_path = numan::vision::build_orb_relative_path(sha256);
            const auto serialized = numan::vision::serialize_orb_features(feat);
            if (!numan::vision::write_orb_file_atomic(cfg.nvme_index_dir, rel_path, serialized)) {
                res.status = 500;
                res.set_content(R"({"error":"nvme_orb_write_failed"})", "application/json");
                return;
            }

            if (!cfg.orb_s3_archive_prefix.empty()) {
                std::string put_err;
                (void)s3.put_object(cfg.orb_s3_archive_prefix + rel_path, serialized, "application/octet-stream", put_err);
            }

            index->add_blob(blob_id, feat.keypoints);
            res.set_content(json{
                {"orb_keypoints_count", feat.keypoints.size()},
                {"orb_feature_path", rel_path},
                {"algo_version", "orb-v1"},
            }.dump(), "application/json");
        } catch (const std::exception& ex) {
            res.status = 400;
            res.set_content(json{{"error", ex.what()}}.dump(), "application/json");
        }
    });

    svr.Post("/internal/vision/v1/index/rebuild", [&cfg, &s3, &index, &index_snapshot_path](const httplib::Request& req, httplib::Response& res) {
        if (!authorize_request(cfg, req, res)) return;
        try {
            const auto body = json::parse(req.body);
            const auto& items = body.at("items");
            const bool finalize = body.value("finalize", false);
            int indexed = 0;
            int skipped = 0;

            for (const auto& it : items) {
                const std::int64_t blob_id = it.at("blob_id").get<std::int64_t>();
                const std::string sha256 = it.at("sha256").get<std::string>();
                const std::string storage_path = it.at("storage_path").get<std::string>();
                std::string feat_path = it.value("orb_feature_path", "");
                if (feat_path.empty()) {
                    feat_path = numan::vision::build_orb_relative_path(sha256);
                }

                std::vector<std::uint8_t> raw_orb;
                numan::vision::ORBFeatureBlob feat;
                bool loaded = numan::vision::read_orb_file(cfg.nvme_index_dir, feat_path, raw_orb) &&
                              numan::vision::deserialize_orb_features(raw_orb, feat);
                if (!loaded && !cfg.orb_s3_archive_prefix.empty()) {
                    std::string err;
                    if (s3.get_object(cfg.orb_s3_archive_prefix + feat_path, raw_orb, err) &&
                        numan::vision::deserialize_orb_features(raw_orb, feat)) {
                        (void)numan::vision::write_orb_file_atomic(cfg.nvme_index_dir, feat_path, raw_orb);
                        loaded = true;
                    }
                }
                if (!loaded) {
                    std::vector<std::uint8_t> img_bytes;
                    std::string err;
                    if (s3.get_object(storage_path, img_bytes, err) &&
                        numan::vision::extract_orb_from_image_bytes(blob_id, sha256, img_bytes, cfg.orb_max_keypoints, feat, err)) {
                        const auto serialized = numan::vision::serialize_orb_features(feat);
                        (void)numan::vision::write_orb_file_atomic(cfg.nvme_index_dir, feat_path, serialized);
                        loaded = true;
                    }
                }
                if (loaded) {
                    index->add_blob(blob_id, feat.keypoints);
                    ++indexed;
                } else {
                    ++skipped;
                }
            }
            if (finalize) {
                (void)index->save_to_disk(index_snapshot_path);
            }
            res.set_content(json{
                {"indexed_blobs", indexed},
                {"skipped_blobs", skipped},
                {"index_backend", index->backend_name()},
            }.dump(), "application/json");
        } catch (const std::exception& ex) {
            res.status = 400;
            res.set_content(json{{"error", ex.what()}}.dump(), "application/json");
        }
    });

    svr.Post("/internal/vision/v1/search/candidates", [&cfg, &s3, &index](const httplib::Request& req, httplib::Response& res) {
        if (!authorize_request(cfg, req, res)) return;
        g_search_requests.fetch_add(1);
        try {
            const auto body = json::parse(req.body);
            const std::int64_t blob_id = body.value("blob_id", std::int64_t{0});
            const std::string sha256 = body.value("sha256", "");
            const std::string storage_path = body.value("storage_path", "");
            const std::string feat_path = body.value("orb_feature_path", "");
            const int top_k = std::clamp(body.value("top_k", 100), 1, 2000);
            const int max_hamming = std::clamp(body.value("max_hamming", 64), 1, 128);

            numan::vision::ORBFeatureBlob query_feat;
            std::vector<std::uint8_t> raw_orb;
            bool loaded = !feat_path.empty() &&
                          numan::vision::read_orb_file(cfg.nvme_index_dir, feat_path, raw_orb) &&
                          numan::vision::deserialize_orb_features(raw_orb, query_feat);
            if (!loaded && !storage_path.empty()) {
                std::vector<std::uint8_t> img_bytes;
                std::string err;
                if (!s3.get_object(storage_path, img_bytes, err) ||
                    !numan::vision::extract_orb_from_image_bytes(blob_id, sha256, img_bytes, cfg.orb_max_keypoints, query_feat, err)) {
                    res.status = 422;
                    res.set_content(json{{"error", err}}.dump(), "application/json");
                    return;
                }
            }

            const auto hits = index->search_candidates(query_feat.keypoints, top_k, max_hamming);
            json arr = json::array();
            for (const auto& h : hits) {
                arr.push_back({
                    {"blob_id", h.blob_id},
                    {"matched_descriptors", h.matched_descriptors},
                    {"best_hamming", h.best_hamming},
                    {"mean_hamming", h.mean_hamming},
                });
            }
            res.set_content(json{
                {"index_backend", index->backend_name()},
                {"candidates", arr},
            }.dump(), "application/json");
        } catch (const std::exception& ex) {
            res.status = 400;
            res.set_content(json{{"error", ex.what()}}.dump(), "application/json");
        }
    });

    svr.Post("/internal/vision/v1/verify/ransac", [&cfg](const httplib::Request& req, httplib::Response& res) {
        if (!authorize_request(cfg, req, res)) return;
        g_ransac_requests.fetch_add(1);
        try {
            const auto body = json::parse(req.body);
            const std::string query_path = body.at("query_orb_feature_path").get<std::string>();
            const double lowe = body.value("lowe_ratio", cfg.lowe_ratio);
            const double reproj = body.value("ransac_reproj_threshold", cfg.ransac_reproj_threshold);
            const auto& candidates = body.at("candidates");

            std::vector<std::uint8_t> q_raw;
            numan::vision::ORBFeatureBlob q_feat;
            if (!numan::vision::read_orb_file(cfg.nvme_index_dir, query_path, q_raw) ||
                !numan::vision::deserialize_orb_features(q_raw, q_feat)) {
                res.status = 404;
                res.set_content(R"({"error":"query_orb_features_not_found"})", "application/json");
                return;
            }

            json results = json::array();
            for (const auto& c : candidates) {
                const std::int64_t c_blob_id = c.at("blob_id").get<std::int64_t>();
                const std::string c_path = c.at("orb_feature_path").get<std::string>();
                std::vector<std::uint8_t> c_raw;
                numan::vision::ORBFeatureBlob c_feat;
                if (!numan::vision::read_orb_file(cfg.nvme_index_dir, c_path, c_raw) ||
                    !numan::vision::deserialize_orb_features(c_raw, c_feat)) {
                    continue;
                }
                const auto vr = numan::vision::verify_geometric_ransac(q_feat, c_feat, lowe, reproj);
                results.push_back({
                    {"blob_id", c_blob_id},
                    {"good_matches", vr.good_matches},
                    {"inliers", vr.inliers},
                    {"inlier_ratio", vr.inlier_ratio},
                    {"homography_score", vr.homography_score},
                    {"homography_valid", vr.homography_valid},
                });
            }
            res.set_content(json{{"results", results}}.dump(), "application/json");
        } catch (const std::exception& ex) {
            res.status = 400;
            res.set_content(json{{"error", ex.what()}}.dump(), "application/json");
        }
    });

    std::cout << "numan-vision-worker listening on 0.0.0.0:" << cfg.port
              << " backend=" << index->backend_name() << std::endl;
    svr.listen("0.0.0.0", cfg.port);
    return 0;
}
