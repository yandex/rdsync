(ns jepsen.rdsync-test
  (:require [clojure.test :refer [deftest is]]
            [jepsen.core :as jepsen]
            [jepsen.rdsync :as rdsync]))

(def valkey-nodes ["valkey1" "valkey2" "valkey3"])

(def zk-nodes ["zoo1" "zoo2" "zoo3"])

(deftest rdsync-test
  (let [test (rdsync/rdsync-test valkey-nodes zk-nodes)
        results (:results (jepsen/run! test))]
    (println "Jepsen summary"
             (merge (select-keys (:set results) [:acknowledged-count :lost-count
                                                 :unexpected-count :recovered-count])
                    (select-keys (:progress results) [:zero-replica-acks :write-availability
                                                      :longest-write-gap-seconds])))
    (is (true? (:valid? results)) (pr-str results))))
